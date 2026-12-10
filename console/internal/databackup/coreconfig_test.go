// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package databackup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A configuration-only copy is what an update's rollback point keeps: Core's
// catalog and the small files beside it, and none of the history.
func TestAConfigOnlyCopyHoldsTheCatalogAndNoHistory(t *testing.T) {
	e, fc := liveStack(t)
	out := filepath.Join(t.TempDir(), "b.tar.gz")
	man, err := Backup(context.Background(), e, out, BackupOptions{CoreConfigOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	_, got := archiveEntries(t, out)
	for path, want := range map[string]string{
		"core-config/fp_database.hdr":          "core-hdr",
		"core-config/meta/catalog.fpm":         "CATALOG@SEQ42", // the snapshot, never the live file
		"core-config/meta/catalog.fpm-journal": "JOURNAL",
	} {
		if got[path] != want {
			t.Errorf("%s = %q, want %q", path, got[path], want)
		}
	}
	for name := range got {
		if strings.HasPrefix(name, "core/") {
			t.Errorf("%s is under core/, where a restore would place it", name)
		}
		for _, history := range []string{"/fractal/", "/wal/", "/blobs/"} {
			if strings.Contains(name, history) {
				t.Errorf("%s travelled: it is history", name)
			}
		}
	}
	for _, s := range man.Services {
		if s == "core" {
			t.Error("the manifest lists core: a restore would take the archive to hold Core's data")
		}
	}
	if man.Core == nil || man.Core.Mode != CoreConfig || man.Core.Captured() {
		t.Fatalf("core capture = %+v", man.Core)
	}
	if !strings.Contains(man.Semantics["core"], "configuration only") || !strings.Contains(man.Semantics["core"], "never put back") {
		t.Errorf("semantics = %q", man.Semantics["core"])
	}
	if len(fc.releasedIDs()) != 1 {
		t.Errorf("released %v, want the one lease", fc.releasedIDs())
	}
}

// The reason the copy has a name of its own: a restore asked for everything,
// core included, must leave Core's data directory exactly as it is.
func TestARestoreNeverPlacesAConfigOnlyCopy(t *testing.T) {
	e, _ := liveStack(t)
	out := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := Backup(context.Background(), e, out, BackupOptions{CoreConfigOnly: true}); err != nil {
		t.Fatal(err)
	}
	before := treeOf(t, e.CoreDir)
	if _, err := Restore(context.Background(), e, out, RestoreOptions{Only: []string{"core", "core-config"}}); err != nil {
		t.Fatal(err)
	}
	if after := treeOf(t, e.CoreDir); after != before {
		t.Errorf("Core's data directory changed:\nbefore %s\nafter  %s", before, after)
	}
	if matches, _ := filepath.Glob(e.CoreDir + ".pre-restore-*"); len(matches) != 0 {
		t.Errorf("Core's data directory was set aside: %v", matches)
	}
}

func treeOf(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.Walk(root, func(p string, st os.FileInfo, err error) error {
		if err != nil || st.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		b.WriteString(strings.TrimPrefix(p, root) + "=" + string(data) + ";")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestAConfigOnlyCopyOfAStoppedCoreLeavesTheHistory(t *testing.T) {
	e, _ := liveStack(t)
	e.ContainerRunning = func(context.Context, string) bool { return false }
	out := filepath.Join(t.TempDir(), "b.tar.gz")
	man, err := Backup(context.Background(), e, out, BackupOptions{CoreConfigOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	_, got := archiveEntries(t, out)
	if got["core-config/meta/catalog.fpm"] != "LIVE-CATALOG-must-not-travel" {
		// Nothing writes a stopped Core's catalog, so the file itself is the copy.
		t.Errorf("catalog = %q", got["core-config/meta/catalog.fpm"])
	}
	for name := range got {
		if strings.Contains(name, "fractal") || strings.Contains(name, "/wal/") || strings.Contains(name, "/blobs/") || strings.Contains(name, "/logs/") {
			t.Errorf("%s travelled", name)
		}
	}
	if man.Core == nil || man.Core.Mode != CoreConfig {
		t.Fatalf("core capture = %+v", man.Core)
	}
}

// Core is never stopped for a copy nothing puts back, whatever was consented to.
func TestAConfigOnlyCopyNeverStopsCore(t *testing.T) {
	e, _ := liveStack(t)
	e.BackupKey = ""
	out := filepath.Join(t.TempDir(), "b.tar.gz")
	_, err := Backup(context.Background(), e, out, BackupOptions{
		CoreConfigOnly: true, StopCore: true,
		ConfirmStop: func(string) bool { t.Error("the operator was asked to stop Core"); return true },
	})
	var notCaptured *CoreNotCapturedError
	if !errors.As(err, &notCaptured) {
		t.Fatalf("err = %v, want Core named as not captured", err)
	}
	if _, statErr := os.Stat(out); statErr != nil {
		t.Errorf("the archive of the other services was not kept: %v", statErr)
	}
}
