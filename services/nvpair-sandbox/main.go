// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// nvpair-sandbox runs a job inside an OpenShell sandbox under a node-owned
// policy, and exposes that policy to peers.
//
// Two modes:
//   - default: JSON-RPC over stdin/stdout (how PAIR will drive it)
//   - --serve: additionally serve GET /v1/policy for peer nodes
package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"nvpair-shared/appdir"
	"nvpair-shared/applog"
	"nvpair-shared/clustertrust"
	"nvpair-shared/jsonrpc"
)

// Version is stamped by the build with -X main.Version=...
var Version = "dev"

type peerFlags []Peer

func (p *peerFlags) String() string { return fmt.Sprint(*p) }

func (p *peerFlags) Set(value string) error {
	id, rawURL, ok := strings.Cut(value, "=")
	if !ok || id == "" || rawURL == "" {
		return fmt.Errorf("peer must be id=url, got %q", value)
	}
	if _, err := url.Parse(rawURL); err != nil {
		return fmt.Errorf("peer %q: %w", id, err)
	}
	*p = append(*p, Peer{ID: id, URL: rawURL})
	return nil
}

func defaultPolicyPath() string {
	if base, err := appdir.Dir(); err == nil {
		return filepath.Join(base, "sandbox", "policy.yaml")
	}
	if cfg, err := os.UserConfigDir(); err == nil {
		return filepath.Join(cfg, "Nvidia Corporation", "Personal AI Router", "sandbox", "policy.yaml")
	}
	return filepath.Join("sandbox", "policy.yaml")
}

func main() {
	resolveLevel := applog.RegisterFlag(nil, slog.LevelInfo)
	policyPath := flag.String("policy", "", "path to the OpenShell policy YAML (default: app data dir/sandbox/policy.yaml). Per-engine overrides live beside it as policy-<engine>.yaml")
	limitsPath := flag.String("limits", "", "path to limits.json (default: beside the policy)")
	envPath := flag.String("env-file", "", "path to env.json with non-secret job env vars (default: beside the policy)")
	settingsPath := flag.String("settings", "", "path to settings.json with the sandbox switch and inference choice (default: beside the policy)")
	openshell := flag.String("openshell", "openshell", "path to the openshell CLI")
	nemoclaw := flag.String("nemoclaw", "nemoclaw", "path to the nemoclaw CLI used to apply the provider/model choice")
	backend := flag.String("backend", "openshell", "job containment path: openshell (ephemeral sandbox under the node policy) or nemoclaw (the registered NemoClaw sandbox)")
	nemoclawSandbox := flag.String("nemoclaw-sandbox", "nemoclaw", "registered NemoClaw sandbox that nemoclaw-backend jobs and agent turns run in")
	serve := flag.String("serve", "", "also serve GET /v1/policy on this address, e.g. 127.0.0.1:14324")
	clusterDir := flag.String("cluster-dir", "", "cluster dir with node.crt/node.key + trusted/ for pinned mTLS")
	nodeID := flag.String("node-id", "", "node identifier shown to peers (default: hostname)")
	allowPlaintext := flag.Bool("allow-plaintext", false, "allow loopback plaintext peers (test only)")
	showVersion := flag.Bool("version", false, "print version and exit")
	var peers peerFlags
	flag.Var(&peers, "peer", "cluster peer as id=url; repeatable")
	flag.Parse()
	applog.Init("nvpair-sandbox", resolveLevel())

	if *showVersion {
		fmt.Println(Version)
		return
	}

	if *policyPath == "" {
		*policyPath = defaultPolicyPath()
	}
	if *limitsPath == "" {
		*limitsPath = filepath.Join(filepath.Dir(*policyPath), "limits.json")
	}
	if *envPath == "" {
		*envPath = filepath.Join(filepath.Dir(*policyPath), "env.json")
	}
	if *settingsPath == "" {
		*settingsPath = filepath.Join(filepath.Dir(*policyPath), "settings.json")
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// Cluster trust, when configured, is live: Watch re-derives membership from
	// the cluster dir every RefreshInterval and every gate (peer dialing, the
	// served policy surface) reads the mesh at decision time, so a node that
	// joins or leaves a cluster while running converges without a restart.
	var mesh *clustertrust.Mesh
	if *clusterDir != "" {
		mesh = clustertrust.Open(*clusterDir)
		go mesh.Watch(ctx, nil)
	}

	id := *nodeID
	if id == "" {
		if mesh != nil && mesh.Clustered() {
			id = mesh.NodeUUID()
		} else {
			id, _ = os.Hostname()
		}
	}

	limits, err := LoadLimits(*limitsPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "nvpair-sandbox: %v\n", err)
		os.Exit(1)
	}
	envStore, err := LoadEnvStore(*envPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "nvpair-sandbox: %v\n", err)
		os.Exit(1)
	}
	settingsStore, err := LoadSettings(*settingsPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "nvpair-sandbox: %v\n", err)
		os.Exit(1)
	}

	// The containment path is chosen once at startup; a typo must refuse the
	// whole service rather than fail on the first job.
	switch *backend {
	case BackendOpenShell, BackendNemoClaw:
	default:
		fmt.Fprintf(os.Stderr, "nvpair-sandbox: unknown --backend %q (want openshell or nemoclaw)\n", *backend)
		os.Exit(1)
	}

	// Runtime detection and the install flow share one view of the host: the
	// same user-local-first resolution, the same CLI paths the flags name, and
	// the same registered sandbox the runner targets.
	detector := NewDetector(*openshell, *nemoclaw)
	detector.Sandbox = *nemoclawSandbox
	detector.Life = ctx
	setup := NewSetup(detector)
	// The model the operator chose for an Ollama-backed sandbox goes to
	// onboarding, so NemoClaw does not pick and pull one of its own.
	setup.OnboardModel = func() string {
		if inf := settingsStore.Get().Inference; inf.Provider == "ollama-local" {
			return inf.Model
		}
		return ""
	}
	// The flow outlives the request that started it but not the worker: on
	// shutdown its install commands are stopped with the rest.
	setup.Life = ctx

	server := &Server{
		NodeID:     id,
		PolicyPath: *policyPath,
		Limits:     limits,
		Settings:   settingsStore,
		ApplyInference: func(actx context.Context, inf Inference) error {
			return ApplyInference(actx, *nemoclaw, inf)
		},
		ApplyInternetAccess: func(actx context.Context, inf Inference) error {
			return ApplyInternetAccess(actx, *nemoclaw, inf)
		},
		RemoveInternetAccess: func(actx context.Context, inf Inference) error {
			return RemoveInternetAccess(actx, *nemoclaw, inf)
		},
		NemoClawAvailable: func() bool { return NemoClawAvailable(*nemoclaw) },
		DetectRuntime: func(actx context.Context) RuntimeStatus {
			rt := detector.Detect(actx)
			// A runtime that was installed with the operator's approval and has
			// degraded since (a reboot cleared the gateway address, a stopped
			// sandbox) is repaired without another click. AutoStart declines
			// while a flow runs and after one that stopped short.
			if rt.State == RuntimeStateNotInstalled || rt.State == RuntimeStateInstalledBroken {
				if cur := settingsStore.Get(); cur.Enabled && cur.InstallApproved {
					_ = setup.AutoStart(ctx)
				}
			}
			return rt
		},
		SetupRun:     setup.Start,
		SetupStatus:  setup.Status,
		SetupElevate: setup.Elevate,
		Runner: &Runner{
			OpenShell:       *openshell,
			PolicyPath:      *policyPath,
			Backend:         *backend,
			NemoClawCLI:     *nemoclaw,
			NemoClawSandbox: *nemoclawSandbox,
			ResolvePolicyPath: func(engine string) (string, error) {
				return ResolvePolicyPath(*policyPath, engine)
			},
			Limits: limits,
			Env:    envStore.All,
		},
		Env:   envStore,
		Peers: peers,
	}

	// Transport for peer reads. An unclustered node gets no client at all, so an
	// unpaired peer is never dialed; plaintext is only reachable when the operator
	// explicitly opts in AND every dialed peer is loopback (checked per call —
	// peers may arrive per request, not only at startup).
	switch {
	case mesh != nil:
		server.RequireTLSPeers = true
		pool := clustertrust.NewPeerClientPool(mesh, 5*time.Second)
		server.ClientFor = func(p Peer) (*http.Client, error) {
			client, ok := pool.Client(p.ID)
			if !ok {
				return nil, fmt.Errorf("peer %q is not a pinned cluster member", p.ID)
			}
			return client, nil
		}
	case *allowPlaintext:
		server.ClientFor = func(p Peer) (*http.Client, error) {
			if !isLoopbackURL(p.URL) {
				return nil, fmt.Errorf("plaintext peer %q is not loopback", p.ID)
			}
			return &http.Client{Timeout: 5 * time.Second}, nil
		}
	default:
		server.ClientFor = func(p Peer) (*http.Client, error) {
			return nil, fmt.Errorf("this node is not clustered; cannot read peer %q policy", p.ID)
		}
	}

	// Apply saved NemoClaw configuration once at startup so the sandbox follows
	// the operator's choice across restarts. Best-effort and off the serving path:
	// a missing CLI or an unregistered sandbox must not stop (or delay) the worker
	// from answering policy and peer reads.
	applySaved := func() {
		cur := settingsStore.Get()
		if !cur.Enabled {
			return
		}
		// Nothing to hand over when NemoClaw is not installed; skip the calls
		// instead of warning on every start of a node that never uses it.
		if !NemoClawAvailable(*nemoclaw) {
			return
		}
		if cur.Inference.Configured() {
			actx, cancelApply := context.WithTimeout(ctx, nemoclawApplyTimeout)
			if err := server.ApplyInference(actx, cur.Inference); err != nil {
				slog.Warn("nemoclaw inference not applied", "provider", cur.Inference.Provider, "model", cur.Inference.Model, "err", err)
			}
			cancelApply()
		}
		// Apply the saved internet switch in both directions: a node restarted
		// after browsing was turned off must not come back with the preset still
		// merged into a live sandbox.
		actx, cancelInternet := context.WithTimeout(ctx, nemoclawApplyTimeout)
		var internetErr error
		if cur.InternetAccess {
			internetErr = server.ApplyInternetAccess(actx, cur.Inference)
		} else {
			internetErr = server.RemoveInternetAccess(actx, cur.Inference)
		}
		if internetErr != nil {
			slog.Warn("nemoclaw internet access not applied", "sandbox", cur.Inference.Sandbox, "internetAccess", cur.InternetAccess, "err", internetErr)
		}
		cancelInternet()
	}

	// The switch is the operator's ask for sandboxed jobs, so an enabled node
	// installs a missing or broken runtime without a second click. Root-only
	// steps still stop the flow and wait for the operator in the panel.
	applyWhenEnabled := func() {
		cur := settingsStore.Get()
		if !cur.Enabled {
			return
		}
		if setup.Ensure(ctx, cur.InstallApproved) {
			applySaved()
		}
	}

	// The flow's finish is the first moment NemoClaw can take the selection, so
	// hand it over then instead of waiting for the next service start.
	setup.OnFinish = func(state string) {
		if state == RuntimeStateReady {
			applySaved()
		}
	}
	// Turning the switch on mid-session runs the same path as a restart.
	server.OnEnabled = func() { go applyWhenEnabled() }

	// Every detection feeds the readiness report the broker advertises. While
	// the sandbox is on, a slow re-check — a runtime read like the panel's,
	// auto-repair included — catches a runtime that breaks while nobody looks.
	detector.OnResult = server.noteRuntime
	go func() {
		ticker := time.NewTicker(readinessRecheckInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if settingsStore.Get().Enabled {
					server.DetectRuntime(ctx)
				}
			}
		}
	}()

	go applyWhenEnabled()

	if *serve != "" {
		if err := startServer(server, *serve, mesh); err != nil {
			fmt.Fprintf(os.Stderr, "nvpair-sandbox: %v\n", err)
			os.Exit(1)
		}
		// Serving is additive, not a separate mode: the stdio loop below keeps
		// running so the broker drives policy/env/jobs while peers read the
		// policy surface. Shutdown is the shared ctx (signal, or stdin EOF under
		// the broker's supervisor).
	}

	codec := jsonrpc.NewCodec(readWriter{r: os.Stdin, w: os.Stdout})
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(ctx, codec) }()
	var serveErr error
	select {
	case serveErr = <-serveDone:
		// Stdin closed: the broker stopped this worker (or died).
	case <-ctx.Done():
		// SIGINT/SIGTERM. The stdin read cannot be interrupted, so the worker
		// stops here instead of waiting for an EOF that may never come.
	}
	// Stop what is still running: jobs, probes and the setup flow each run in
	// their own process group, which the cancelled context kills, so nothing
	// this worker started outlives it. The broker allows a few seconds before
	// it signals, so the handlers get a short, bounded settle.
	cancel()
	if !server.Drain(shutdownDrain) {
		slog.Warn("sandbox requests still running at shutdown")
	}
	if serveErr != nil && serveErr != io.EOF {
		fmt.Fprintf(os.Stderr, "nvpair-sandbox: %v\n", serveErr)
		os.Exit(1)
	}
}

// shutdownDrain bounds the wait for in-flight requests at exit. It stays under
// the broker's stop grace (3 s) so an orderly stop never escalates to a signal.
const shutdownDrain = 2 * time.Second

// startServer serves the peer policy surface. With a cluster dir the listener
// is mTLS from the start: the handshake resolves the node's leaf per connection
// (mesh.ServerTLSConfig), so the same bound listener refuses connections while
// unclustered and serves pinned peers after a join — no rebind. Without a
// cluster dir the surface is plaintext and must bind loopback.
func startServer(server *Server, addr string, mesh *clustertrust.Mesh) error {
	handler := server.PolicyHandler()
	useTLS := mesh != nil
	if useTLS {
		inner := handler
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, ok := mesh.VerifyClientPin(r); !ok {
				http.Error(w, "client certificate is not a pinned cluster peer", http.StatusForbidden)
				return
			}
			inner.ServeHTTP(w, r)
		})
	} else {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return fmt.Errorf("parse listen address %s: %w", addr, err)
		}
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
			return fmt.Errorf("plaintext policy surface must bind loopback, got %s", addr)
		}
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	if useTLS {
		cfg := mesh.ServerTLSConfig()
		cfg.MinVersion = tls.VersionTLS12
		srv.TLSConfig = cfg
		go srv.ServeTLS(ln, "", "")
	} else {
		go srv.Serve(ln)
	}
	fmt.Fprintf(os.Stderr, "nvpair-sandbox: serving %s on %s (tls=%v)\n", peerPolicyPath, addr, useTLS)
	return nil
}

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// readWriter adapts stdio to the codec's io.ReadWriter.
type readWriter struct {
	r io.Reader
	w io.Writer
}

func (rw readWriter) Read(p []byte) (int, error)  { return rw.r.Read(p) }
func (rw readWriter) Write(p []byte) (int, error) { return rw.w.Write(p) }
