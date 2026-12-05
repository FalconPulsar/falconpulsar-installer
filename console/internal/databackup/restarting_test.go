// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package databackup

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// A service that keeps failing and being started again is what a failed
// update leaves behind. The backup taken before the next update must still be
// made: the service is stopped, copied cold with its journal, and started
// again as it was.
func TestBackupStopsAServiceThatKeepsRestarting(t *testing.T) {
	for _, tc := range []struct {
		name string
		// seenAtFirst: Docker already says "restarting" before the first exec.
		seenAtFirst bool
	}{{"seen before the snapshot", true}, {"seen when the snapshot fails", false}} {
		t.Run(tc.name, func(t *testing.T) {
			e := fakeStack(t)
			const gw = "falconpulsar-ai-gateway"
			var calls []string
			stopped := false
			e.ContainerRunning = func(_ context.Context, c string) bool { return c == gw && !stopped }
			execs := 0
			e.ContainerRestarting = func(_ context.Context, c string) bool {
				return c == gw && !stopped && (tc.seenAtFirst || execs > 0)
			}
			e.DockerExec = func(_ context.Context, c string, _ []string) error {
				execs++
				return errors.New("Container is restarting, wait until the container is running")
			}
			e.StopContainer = func(_ context.Context, c string) error { calls = append(calls, "stop "+c); stopped = true; return nil }
			e.StartContainer = func(_ context.Context, c string) error { calls = append(calls, "start "+c); return nil }

			dst := filepath.Join(t.TempDir(), "b.tar.gz")
			man, err := Backup(context.Background(), e, dst, BackupOptions{})
			if err != nil {
				t.Fatalf("the backup must be made: %v", err)
			}
			got := entries(t, dst)
			if got["gateway/conversations.db"] != "conv-bytes" || got["gateway/conversations.db-wal"] != "conv-wal" {
				t.Errorf("the cold copy must carry the file and its journal: %v", got)
			}
			if !strings.Contains(man.Semantics["gateway"], "kept restarting") {
				t.Errorf("the manifest must say how the copy was made, got %q", man.Semantics["gateway"])
			}
			if strings.Join(calls, ", ") != "stop "+gw+", start "+gw {
				t.Errorf("stopped once and started again, got %v", calls)
			}
			if tc.seenAtFirst && execs != 0 {
				t.Errorf("no snapshot is tried in a container known to be restarting, got %d", execs)
			}
		})
	}
}

// A snapshot that fails in a container that runs well is still an error: the
// cold copy is not a way around a real failure.
func TestBackupDoesNotStopAServiceThatRunsWell(t *testing.T) {
	e := fakeStack(t)
	e.ContainerRunning = func(_ context.Context, c string) bool { return c == "falconpulsar-ai-gateway" }
	e.ContainerRestarting = func(context.Context, string) bool { return false }
	e.DockerExec = func(context.Context, string, []string) error { return errors.New("disk full") }
	e.StopContainer = func(context.Context, string) error { t.Fatal("must not stop a healthy service"); return nil }
	e.StartContainer = func(context.Context, string) error { return nil }
	_, err := Backup(context.Background(), e, filepath.Join(t.TempDir(), "b.tar.gz"), BackupOptions{})
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("want the snapshot's own error, got %v", err)
	}
}
