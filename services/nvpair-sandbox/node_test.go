// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type tarEntry struct {
	name     string
	body     string
	mode     int64
	typeflag byte
	link     string
}

// nodeTarball builds a release-shaped tar.gz: every entry under prefix/.
func nodeTarball(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Mode: e.mode, Typeflag: e.typeflag, Linkname: e.link}
		if e.typeflag == tar.TypeReg {
			hdr.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if e.typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func releaseEntries(prefix string) []tarEntry {
	return []tarEntry{
		{name: prefix + "/", typeflag: tar.TypeDir, mode: 0o755},
		{name: prefix + "/bin/", typeflag: tar.TypeDir, mode: 0o755},
		{name: prefix + "/bin/node", typeflag: tar.TypeReg, mode: 0o755, body: "#!/bin/sh\necho " + pairNodeVersion + "\n"},
		{name: prefix + "/lib/node_modules/npm/bin/npm-cli.js", typeflag: tar.TypeReg, mode: 0o755, body: "#!/bin/sh\necho 11.6.2\n"},
		{name: prefix + "/bin/npm", typeflag: tar.TypeSymlink, link: "../lib/node_modules/npm/bin/npm-cli.js"},
	}
}

// fakeDist serves a release dir from memory, the way nodejs.org lays it out.
func fakeDist(t *testing.T, arch string, tarball []byte, digest string) nodeFetch {
	t.Helper()
	name := "node-" + pairNodeVersion + "-linux-" + arch + ".tar.gz"
	if digest == "" {
		sum := sha256.Sum256(tarball)
		digest = hex.EncodeToString(sum[:])
	}
	files := map[string][]byte{
		nodeDist() + "/SHASUMS256.txt": []byte(strings.Repeat("0", 64) + "  node-" + pairNodeVersion + "-darwin-arm64.tar.gz\n" +
			digest + "  " + name + "\n"),
		nodeDist() + "/" + name: tarball,
	}
	return func(_ context.Context, url string) (io.ReadCloser, error) {
		body, ok := files[url]
		if !ok {
			return nil, errors.New("404 " + url)
		}
		return io.NopCloser(bytes.NewReader(body)), nil
	}
}

func TestInstallNodeUnpacksAVerifiedRelease(t *testing.T) {
	unixOnly(t)
	home := isolateHome(t)
	t.Setenv("NODEJS_ORG_MIRROR", "")
	prefix := "node-" + pairNodeVersion + "-linux-x64"
	fetch := fakeDist(t, "x64", nodeTarball(t, releaseEntries(prefix)), "")

	if err := installNode(context.Background(), home, "amd64", fetch); err != nil {
		t.Fatalf("install: %v", err)
	}
	bin := filepath.Join(home, ".local", "share", "nvidia-pair", "node", pairNodeVersion, "bin")
	out, err := exec.Command(filepath.Join(bin, "npm")).Output()
	if err != nil || strings.TrimSpace(string(out)) != "11.6.2" {
		t.Fatalf("bin/npm through its symlink = %q, %v", out, err)
	}
	// Detection finds it first, so every NemoClaw child uses it.
	t.Setenv("PATH", "")
	if got, err := resolveRuntimeExecutable("node"); err != nil || got != filepath.Join(bin, "node") {
		t.Fatalf("resolved node = %q, %v", got, err)
	}
	// A second install keeps the first and fetches nothing.
	if err := installNode(context.Background(), home, "amd64", func(context.Context, string) (io.ReadCloser, error) {
		return nil, errors.New("must not fetch")
	}); err != nil {
		t.Fatalf("reinstall: %v", err)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(home, ".local", "share", "nvidia-pair", "node", ".install-*")); len(leftovers) != 0 {
		t.Fatalf("staging dirs left behind: %v", leftovers)
	}
}

func TestInstallNodeRefusesADigestMismatch(t *testing.T) {
	home := isolateHome(t)
	prefix := "node-" + pairNodeVersion + "-linux-arm64"
	fetch := fakeDist(t, "arm64", nodeTarball(t, releaseEntries(prefix)), strings.Repeat("ab", 32))
	err := installNode(context.Background(), home, "arm64", fetch)
	if err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("install = %v, want a digest refusal", err)
	}
	if _, statErr := os.Stat(pairNodeDir(home)); !os.IsNotExist(statErr) {
		t.Fatal("nothing may be installed from an unverified download")
	}
}

func TestInstallNodeRefusesEntriesOutsideTheTree(t *testing.T) {
	unixOnly(t)
	prefix := "node-" + pairNodeVersion + "-linux-x64"
	cases := map[string][]tarEntry{
		"parent path":   append(releaseEntries(prefix), tarEntry{name: prefix + "/../../evil", typeflag: tar.TypeReg, mode: 0o644, body: "x"}),
		"absolute link": append(releaseEntries(prefix), tarEntry{name: prefix + "/bin/sh", typeflag: tar.TypeSymlink, link: "/bin/sh"}),
		"escaping link": append(releaseEntries(prefix), tarEntry{name: prefix + "/bin/up", typeflag: tar.TypeSymlink, link: "../../../../etc/passwd"}),
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			home := isolateHome(t)
			err := installNode(context.Background(), home, "amd64", fakeDist(t, "x64", nodeTarball(t, entries), ""))
			if err == nil || !strings.Contains(err.Error(), "outside its tree") {
				t.Fatalf("install = %v, want a refusal", err)
			}
			if _, statErr := os.Stat(pairNodeDir(home)); !os.IsNotExist(statErr) {
				t.Fatal("a refused archive must leave nothing installed")
			}
		})
	}
}

func TestInstallNodeOnAnUnsupportedArchitecture(t *testing.T) {
	home := isolateHome(t)
	err := installNode(context.Background(), home, "riscv64", func(context.Context, string) (io.ReadCloser, error) {
		return nil, errors.New("must not fetch")
	})
	if !errors.Is(err, ErrNodeArchUnsupported) {
		t.Fatalf("install = %v, want ErrNodeArchUnsupported", err)
	}
}

func TestNodeDistHonoursAnHTTPSMirrorOnly(t *testing.T) {
	t.Setenv("NODEJS_ORG_MIRROR", "https://mirror.example/node/")
	if got := nodeDist(); got != "https://mirror.example/node/"+pairNodeVersion {
		t.Fatalf("dist = %q", got)
	}
	t.Setenv("NODEJS_ORG_MIRROR", "http://mirror.example/node")
	if got := nodeDist(); got != nodeDistBase+"/"+pairNodeVersion {
		t.Fatalf("a plaintext mirror must be ignored, dist = %q", got)
	}
}

func TestPairDataDirFollowsXDG(t *testing.T) {
	unixOnly(t)
	t.Setenv("XDG_DATA_HOME", "/data")
	if got := pairDataDir("/home/op"); got != "/data/nvidia-pair" {
		t.Fatalf("data dir = %q", got)
	}
	t.Setenv("XDG_DATA_HOME", "relative")
	if got := pairDataDir("/home/op"); got != "/home/op/.local/share/nvidia-pair" {
		t.Fatalf("a relative XDG_DATA_HOME must be ignored, data dir = %q", got)
	}
}
