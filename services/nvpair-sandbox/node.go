// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

// node.go installs the Node.js NemoClaw runs on when the host has none, or one
// older than NemoClaw's floor. Distribution packages are usually below it
// (Debian 13 ships 20, Ubuntu 24.04 ships 18), so without this the automatic
// install stopped on the very distributions NemoClaw supports.
//
// The install is user-level and self-contained: the official linux tarball for
// the host's architecture, pinned to one version, checked against the
// SHASUMS256.txt nodejs.org publishes beside it, and unpacked into PAIR's own
// data dir. Nothing is written outside that dir and no root is needed. The bin
// dir leads the user-local lookup (homeBinDirs), so detection, every probe and
// every NemoClaw child use this Node once it exists.

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// pairNodeVersion is the Node.js release PAIR installs: the Active LTS line on
// 2026-10-28 (v24, "Krypton"), above NemoClaw's >=22.19.0 engines floor.
const pairNodeVersion = "v24.22.1"

const (
	// nodeDistBase is where the release and its checksums are fetched from. An
	// https mirror in NODEJS_ORG_MIRROR (the variable nvm and node-gyp honour)
	// replaces it, for networks that cannot reach nodejs.org.
	nodeDistBase = "https://nodejs.org/dist"
	// nodeMaxDownload bounds the tarball (about 55 MB for x64) and
	// nodeMaxUnpacked the extracted tree (about 190 MB), so a hostile mirror
	// cannot fill the disk.
	nodeMaxDownload = 256 << 20
	nodeMaxUnpacked = 1 << 30
	nodeMaxShasums  = 1 << 20
)

// ErrNodeArchUnsupported means PAIR has no Node.js build for this host.
var ErrNodeArchUnsupported = errors.New("PAIR installs Node.js on x86_64 and arm64 Linux only")

// nodeFetch opens one URL. Production uses HTTPS; tests serve files from memory.
type nodeFetch func(ctx context.Context, url string) (io.ReadCloser, error)

// nodeArch maps Go's architecture name to the one Node.js release files use.
func nodeArch(goarch string) (string, bool) {
	switch goarch {
	case "amd64":
		return "x64", true
	case "arm64":
		return "arm64", true
	}
	return "", false
}

// pairDataDir is PAIR's per-user data dir for large, regenerable payloads:
// $XDG_DATA_HOME/nvidia-pair, else ~/.local/share/nvidia-pair. It deliberately
// avoids the app-data dir, whose "Nvidia Corporation/Personal AI Router" path
// has spaces that shell-built commands in npm tooling handle badly.
func pairDataDir(home string) string {
	if dir := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, "nvidia-pair")
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".local", "share", "nvidia-pair")
}

// pairNodeDir is where pairNodeVersion is unpacked.
func pairNodeDir(home string) string {
	base := pairDataDir(home)
	if base == "" {
		return ""
	}
	return filepath.Join(base, "node", pairNodeVersion)
}

// nodeDist is the release dir for pairNodeVersion.
func nodeDist() string {
	base := nodeDistBase
	if mirror := strings.TrimRight(os.Getenv("NODEJS_ORG_MIRROR"), "/"); strings.HasPrefix(mirror, "https://") {
		base = mirror
	}
	return base + "/" + pairNodeVersion
}

// installNode downloads, verifies and unpacks pairNodeVersion into
// pairNodeDir(home). An existing install is kept. The tarball is written to a
// temporary file and hashed while it downloads; nothing is unpacked unless the
// digest matches the published one, and the tree only appears at its final
// path once it is complete.
func installNode(ctx context.Context, home, goarch string, fetch nodeFetch) error {
	arch, ok := nodeArch(goarch)
	if !ok {
		return ErrNodeArchUnsupported
	}
	dest := pairNodeDir(home)
	if dest == "" {
		return errors.New("no home directory to install Node.js into")
	}
	if fileExists(filepath.Join(dest, "bin", "node")) {
		return nil
	}
	name := "node-" + pairNodeVersion + "-linux-" + arch
	tarball := name + ".tar.gz"

	want, err := publishedDigest(ctx, fetch, tarball)
	if err != nil {
		return err
	}

	parent := filepath.Dir(dest)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", parent, err)
	}
	work, err := os.MkdirTemp(parent, ".install-*")
	if err != nil {
		return fmt.Errorf("create a staging dir: %w", err)
	}
	defer os.RemoveAll(work)

	archive, err := downloadVerified(ctx, fetch, nodeDist()+"/"+tarball, work, want)
	if err != nil {
		return err
	}
	tree := filepath.Join(work, "tree")
	if err := unpackNode(archive, name, tree); err != nil {
		return err
	}
	if !fileExists(filepath.Join(tree, "bin", "node")) {
		return fmt.Errorf("%s has no bin/node", tarball)
	}
	if err := os.Rename(tree, dest); err != nil {
		// Another flow may have finished the same install first.
		if fileExists(filepath.Join(dest, "bin", "node")) {
			return nil
		}
		return fmt.Errorf("place Node.js at %s: %w", dest, err)
	}
	return nil
}

// publishedDigest reads the sha256 nodejs.org publishes for one release file.
func publishedDigest(ctx context.Context, fetch nodeFetch, file string) (string, error) {
	body, err := fetch(ctx, nodeDist()+"/SHASUMS256.txt")
	if err != nil {
		return "", fmt.Errorf("fetch the Node.js checksums: %w", err)
	}
	defer body.Close()
	scanner := bufio.NewScanner(io.LimitReader(body, nodeMaxShasums))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 2 && fields[1] == file && len(fields[0]) == sha256.Size*2 {
			return strings.ToLower(fields[0]), nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("read the Node.js checksums: %w", err)
	}
	return "", fmt.Errorf("the Node.js checksums list no %s", file)
}

// downloadVerified saves url into dir and returns the file only when its
// sha256 equals want.
func downloadVerified(ctx context.Context, fetch nodeFetch, url, dir, want string) (string, error) {
	body, err := fetch(ctx, url)
	if err != nil {
		return "", fmt.Errorf("download Node.js: %w", err)
	}
	defer body.Close()
	out, err := os.CreateTemp(dir, "node-*.tar.gz")
	if err != nil {
		return "", err
	}
	defer out.Close()
	digest := sha256.New()
	written, err := io.Copy(io.MultiWriter(out, digest), io.LimitReader(body, nodeMaxDownload+1))
	if err != nil {
		return "", fmt.Errorf("download Node.js: %w", err)
	}
	if written > nodeMaxDownload {
		return "", fmt.Errorf("the Node.js download exceeds %d MiB", nodeMaxDownload>>20)
	}
	if got := hex.EncodeToString(digest.Sum(nil)); got != want {
		return "", fmt.Errorf("the Node.js download does not match its published sha256 (got %s, want %s)", got, want)
	}
	return out.Name(), out.Close()
}

// unpackNode extracts the release tree under prefix/ into dest. Entries that
// would land outside dest — absolute or parent paths, links pointing out — fail
// the install rather than being skipped, since a release never contains them.
func unpackNode(archive, prefix, dest string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("read the Node.js archive: %w", err)
	}
	defer gz.Close()
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	var unpacked int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read the Node.js archive: %w", err)
		}
		rel, ok := strings.CutPrefix(hdr.Name, prefix+"/")
		if !ok || rel == "" {
			continue
		}
		target, err := withinDir(dest, rel)
		if err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			unpacked += hdr.Size
			if unpacked > nodeMaxUnpacked {
				return fmt.Errorf("the Node.js archive unpacks past %d MiB", nodeMaxUnpacked>>20)
			}
			if err := writeEntry(tr, target, hdr.FileInfo().Mode().Perm()|0o400); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if filepath.IsAbs(hdr.Linkname) {
				return fmt.Errorf("the Node.js archive links %s outside its tree", rel)
			}
			linkRel, err := filepath.Rel(dest, filepath.Join(filepath.Dir(target), hdr.Linkname))
			if err != nil || linkRel == ".." || strings.HasPrefix(linkRel, ".."+string(filepath.Separator)) {
				return fmt.Errorf("the Node.js archive links %s outside its tree", rel)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
		case tar.TypeLink:
			linkName, ok := strings.CutPrefix(hdr.Linkname, prefix+"/")
			if !ok {
				return fmt.Errorf("the Node.js archive hard-links %s outside its tree", rel)
			}
			source, err := withinDir(dest, linkName)
			if err != nil {
				return err
			}
			if err := os.Link(source, target); err != nil {
				return err
			}
		}
	}
}

// withinDir joins rel onto dir and refuses anything that escapes it.
func withinDir(dir, rel string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(rel))
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("the Node.js archive has an entry outside its tree: %s", rel)
	}
	return filepath.Join(dir, clean), nil
}

func writeEntry(r io.Reader, target string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, r); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// httpsFetch opens url over HTTPS with the default transport, which honours
// HTTPS_PROXY and NO_PROXY.
func httpsFetch(ctx context.Context, url string) (io.ReadCloser, error) {
	if !strings.HasPrefix(url, "https://") {
		return nil, fmt.Errorf("refusing a non-https download: %s", url)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return resp.Body, nil
}
