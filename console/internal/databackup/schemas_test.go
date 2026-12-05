// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2024-2026 FalconPulsar Contributors

package databackup

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// A data backup from before the AI Gateway moved its record puts SQLite
// files back. The Gateway refuses to start on a file whose tables already
// hold rows in the database, so each of its two schemas makes room for the
// files that belong to it, and only for those.
func TestLegacyRecordsRestoredNamesTheGatewaysTwoSchemas(t *testing.T) {
	dir := t.TempDir()
	e := Env{GatewayDir: dir, EngineDir: filepath.Join(dir, "none"), CopilotDir: filepath.Join(dir, "none")}
	put := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	all := map[string]bool{"gateway": true, "engine": true, "copilot": true}

	if got := LegacyRecordsRestored(e, all); len(got) != 0 {
		t.Errorf("no file: %v", got)
	}
	put("conversations.db")
	if got := LegacyRecordsRestored(e, all); !reflect.DeepEqual(got, []string{GatewayHistorySchema}) {
		t.Errorf("a history file alone: %v", got)
	}
	put("ssr.db")
	if got := LegacyRecordsRestored(e, all); !reflect.DeepEqual(got, []string{"gateway", GatewayHistorySchema}) {
		t.Errorf("both kinds: %v", got)
	}
	// A restore that left the gateway out touched none of its files.
	if got := LegacyRecordsRestored(e, map[string]bool{"engine": true}); len(got) != 0 {
		t.Errorf("gateway not restored: %v", got)
	}
}

// The history schema is the gateway login's, and is not one a
// configuration backup may name.
func TestTheHistorySchemaBelongsToTheGatewayLogin(t *testing.T) {
	if owner, ok := schemaOwner(GatewayHistorySchema); !ok || owner != "gateway" {
		t.Errorf("owner = %q, %v", owner, ok)
	}
	if _, ok := KnownServiceSchema(GatewayHistorySchema); ok {
		t.Error("the history schema is listed as a configuration schema")
	}
	if _, ok := schemaOwner("public"); ok {
		t.Error("public may be set aside")
	}
}
