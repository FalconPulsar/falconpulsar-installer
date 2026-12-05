// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package rollback

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A machine with no backup key gets a point without data from the
// installer's upgrade. The one archive from before that update is the one
// the installer made before the move; the refusal names it.
func TestMoveBackupHintNamesTheNewestArchive(t *testing.T) {
	home := t.TempDir()
	if got := moveBackupHint(home); got != "" {
		t.Fatalf("no archive, no hint: %q", got)
	}
	dir := filepath.Join(home, "backups")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"before-database-20261204T101010Z.tar.gz", "before-database-20261205T213254Z.tar.gz", "other.tar.gz"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got := moveBackupHint(home)
	if !strings.Contains(got, "before-database-20261205T213254Z.tar.gz") || strings.Contains(got, "20261204") {
		t.Fatalf("the newest archive is named, and only it: %q", got)
	}
	if !strings.Contains(got, "not Core's data") {
		t.Fatalf("the hint says what the archive does not hold: %q", got)
	}
}
