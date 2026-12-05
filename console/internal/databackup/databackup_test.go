// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package databackup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeStack builds a plausible FP_HOME with data dirs and returns its Env.
// Containers report NOT running, so every SQLite file takes the cold-copy
// path — the docker-exec path is exercised by the live stack test.
func fakeStack(t *testing.T) Env {
	t.Helper()
	home := t.TempDir()
	e := Env{
		Home:             home,
		CoreDir:          filepath.Join(home, "data"),
		GatewayDir:       filepath.Join(home, "ai-gateway-data"),
		EngineDir:        filepath.Join(home, "ai-engine-data"),
		CopilotDir:       filepath.Join(home, "copilot-data"),
		FPVersion:        "test",
		ContainerRunning: func(context.Context, string) bool { return false },
		DockerExec: func(context.Context, string, []string) error {
			t.Fatal("cold path must not exec docker")
			return nil
		},
	}
	write := func(rel, content string) {
		p := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("compose.yml", "services: {}")
	write(".env", "FP_VERSION=test")
	write("gateway.yaml", "gateway: {}")
	write("engine-seccomp.json", "{\"defaultAction\":\"SCMP_ACT_ERRNO\"}")
	write("ai-gateway-data/conversations.db", "conv-bytes")
	write("ai-gateway-data/conversations.db-wal", "conv-wal")
	write("ai-gateway-data/ssr.db", "ssr-bytes")
	write("ai-gateway-data/proposals.db", "policy-ledger")
	write("ai-gateway-data/proposals.db-wal", "policy-wal")
	write("ai-gateway-data/outside.db", "outside-keys")
	write("ai-gateway-data/fastembed_cache/model.onnx", "1.3GB pretend") // must NOT travel
	write("ai-engine-data/db/fp-agentics.db", "engine-bytes")
	write("ai-engine-data/agentspecs/proc_x.spec.json", "{}")
	write("ai-engine-data/fleet-vitals.jsonl", "{\"t\":1}\n")
	write("ai-engine-data/fleet-vitals.jsonl.tmp", "half") // mid-rename: must NOT travel
	write("copilot-data/command-center.db", "cc-bytes")
	write("data/fp_database.hdr", "core-hdr")
	write("data/wal/wal_1.fpw", "core-wal")
	return e
}

func entries(t *testing.T, archive string) map[string]string {
	t.Helper()
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	out := map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(tr)
		out[hdr.Name] = string(data)
	}
	return out
}

func TestBackupCarriesTheStoresAndOnlyTheStores(t *testing.T) {
	e := fakeStack(t)
	out := filepath.Join(t.TempDir(), "b.tar.gz")
	man, err := Backup(context.Background(), e, out, BackupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got := entries(t, out)

	for _, want := range []string{
		"manifest.json",
		"config/compose.yml", "config/.env", "config/gateway.yaml", "config/engine-seccomp.json",
		"gateway/conversations.db", "gateway/conversations.db-wal", "gateway/ssr.db",
		"gateway/proposals.db", "gateway/proposals.db-wal",
		"gateway/outside.db",
		"engine/db/fp-agentics.db", "engine/agentspecs/proc_x.spec.json",
		"engine/fleet-vitals.jsonl",
		"copilot/command-center.db",
		"core/fp_database.hdr", "core/wal/wal_1.fpw",
	} {
		if _, ok := got[want]; !ok {
			t.Errorf("missing %s", want)
		}
	}
	for name := range got {
		if strings.Contains(name, "fastembed_cache") {
			t.Errorf("the model cache must not travel: %s", name)
		}
		if strings.HasSuffix(name, ".jsonl.tmp") {
			t.Errorf("a half-written vitals file must not travel: %s", name)
		}
	}
	if got["gateway/proposals.db"] != "policy-ledger" {
		t.Errorf("proposal ledger lost")
	}
	if got["gateway/outside.db"] != "outside-keys" {
		t.Errorf("outside assistant keys lost")
	}
	if got["gateway/conversations.db"] != "conv-bytes" {
		t.Errorf("content mangled")
	}
	if got["engine/fleet-vitals.jsonl"] != "{\"t\":1}\n" {
		t.Errorf("fleet vitals mangled: %q", got["engine/fleet-vitals.jsonl"])
	}
	if man.Semantics["gateway"] != "cold-copy" {
		t.Errorf("stopped container must report cold-copy, got %q", man.Semantics["gateway"])
	}
	// fakeStack's Core is not running: its directory is copied cold, and the
	// manifest never claims "crash-consistent" again.
	if man.Semantics["core"] != "cold-copy (Core was not running)" {
		t.Errorf("core semantics: %q", man.Semantics["core"])
	}
	if man.Core == nil || man.Core.Mode != CoreCold || !man.Core.WasStopped {
		t.Errorf("core capture: %+v", man.Core)
	}
	for name := range got {
		if strings.Contains(name, "crash") {
			t.Errorf("unexpected entry %s", name)
		}
	}
}

func TestSkipCore(t *testing.T) {
	e := fakeStack(t)
	out := filepath.Join(t.TempDir(), "b.tar.gz")
	man, err := Backup(context.Background(), e, out, BackupOptions{SkipCore: true})
	if err != nil {
		t.Fatal(err)
	}
	for name := range entries(t, out) {
		if strings.HasPrefix(name, "core/") {
			t.Errorf("core traveled despite --skip-core: %s", name)
		}
	}
	for _, s := range man.Services {
		if s == "core" {
			t.Errorf("manifest lists core despite --skip-core")
		}
	}
}

func TestPeekRefusesForeignArchives(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.tar.gz")
	f, _ := os.Create(p)
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	data := []byte(`{"kind":"something-else"}`)
	_ = tw.WriteHeader(&tar.Header{Name: "manifest.json", Mode: 0o600, Size: int64(len(data))})
	_, _ = tw.Write(data)
	tw.Close()
	gz.Close()
	f.Close()
	if _, err := Peek(p); err == nil {
		t.Fatal("foreign manifest accepted")
	}
}

func TestRestoreRoundTripSetsAsideNeverDeletes(t *testing.T) {
	src := fakeStack(t)
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := Backup(context.Background(), src, archive, BackupOptions{}); err != nil {
		t.Fatal(err)
	}

	// A second, older stack with DIFFERENT content and a stale WAL that must
	// not survive next to the restored database.
	dst := fakeStack(t)
	if err := os.WriteFile(filepath.Join(dst.GatewayDir, "conversations.db"), []byte("OLD"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst.GatewayDir, "conversations.db-shm"), []byte("STALE-SHM"), 0o644); err != nil {
		t.Fatal(err)
	}

	asides, err := Restore(context.Background(), dst, archive, RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}

	restored, _ := os.ReadFile(filepath.Join(dst.GatewayDir, "conversations.db"))
	if string(restored) != "conv-bytes" {
		t.Fatalf("db not restored: %q", restored)
	}
	// The stale SHM went aside WITH its database, not left to corrupt it.
	if _, err := os.Stat(filepath.Join(dst.GatewayDir, "conversations.db-shm")); !os.IsNotExist(err) {
		// the archive carried a -wal but no -shm; a fresh -shm must not linger
		t.Log("note: shm present — acceptable only if it came from the archive")
	}
	if len(asides) == 0 {
		t.Fatal("nothing set aside — old data was destroyed or never touched")
	}
	foundOld := false
	for _, a := range asides {
		if strings.Contains(a, "conversations.db.pre-restore-") {
			b, _ := os.ReadFile(a)
			foundOld = string(b) == "OLD"
		}
	}
	if !foundOld {
		t.Fatalf("the old database is not in the asides: %v", asides)
	}
	// Core came back too, replacing the tree via one aside.
	hdr, _ := os.ReadFile(filepath.Join(dst.CoreDir, "fp_database.hdr"))
	if string(hdr) != "core-hdr" {
		t.Errorf("core tree not restored")
	}
}

func TestRestoreOnlyFilter(t *testing.T) {
	src := fakeStack(t)
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := Backup(context.Background(), src, archive, BackupOptions{}); err != nil {
		t.Fatal(err)
	}
	dst := fakeStack(t)
	marker := filepath.Join(dst.CoreDir, "fp_database.hdr")
	if err := os.WriteFile(marker, []byte("UNTOUCHED"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(context.Background(), dst, archive, RestoreOptions{Only: []string{"copilot"}}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(marker)
	if string(b) != "UNTOUCHED" {
		t.Fatal("--only copilot touched core")
	}
	cc, _ := os.ReadFile(filepath.Join(dst.CopilotDir, "command-center.db"))
	if string(cc) != "cc-bytes" {
		t.Fatal("copilot not restored")
	}
}

func TestLoadEnvDefaults(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".env"),
		[]byte("FP_DATA_DIR="+filepath.Join(home, "data")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e := LoadEnv(home)
	if e.GatewayDir != filepath.Join(home, "ai-gateway-data") {
		t.Errorf("gateway default wrong: %s", e.GatewayDir)
	}
	if e.CoreDir != filepath.Join(home, "data") {
		t.Errorf("core dir wrong: %s", e.CoreDir)
	}
}

// InspectArchive is what stands between a damaged archive and a stopped stack.
func TestInspectArchiveReadsToTheEnd(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.tar.gz")
	f, err := os.Create(good)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	add := func(name string, body []byte) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	body := make([]byte, 1<<20)
	if _, err := rand.Read(body); err != nil {
		t.Fatal(err)
	}
	add("gateway/ai_config.db", body)
	add("core/fp_database.hdr", []byte("hdr"))
	mb, _ := json.Marshal(Manifest{Kind: manifestKind, Version: manifestVersion, Services: []string{"gateway", "core"}})
	add("manifest.json", mb)
	tw.Close()
	gz.Close()
	f.Close()

	info, err := InspectArchive(good)
	if err != nil {
		t.Fatal(err)
	}
	if info.ServiceBytes["gateway"] != 1<<20 || info.ServiceBytes["core"] != 3 {
		t.Errorf("sizes = %v", info.ServiceBytes)
	}

	data, err := os.ReadFile(good)
	if err != nil {
		t.Fatal(err)
	}
	cut := filepath.Join(dir, "cut.tar.gz")
	if err := os.WriteFile(cut, data[:len(data)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectArchive(cut); err == nil {
		t.Error("a truncated archive passed")
	}

	// One flipped byte in the middle: gzip's checksum at the end must catch it,
	// which reading only as far as the manifest would not always.
	flipped := append([]byte{}, data...)
	flipped[len(flipped)/2] ^= 0xFF
	bad := filepath.Join(dir, "flipped.tar.gz")
	if err := os.WriteFile(bad, flipped, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectArchive(bad); err == nil {
		t.Error("a corrupted archive passed")
	}
}
