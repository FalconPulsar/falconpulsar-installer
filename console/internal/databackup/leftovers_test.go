// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package databackup

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakePsql answers each statement by its first matching prefix and records
// every statement it was given.
type fakePsql struct {
	answers map[string]string
	fail    string // a statement containing this fails
	ran     []string
}

func (f *fakePsql) env(t *testing.T) Env {
	t.Helper()
	home := t.TempDir()
	e := Env{GatewayDir: filepath.Join(home, "ai-gateway-data"), EngineDir: filepath.Join(home, "ai-engine-data"),
		CopilotDir: filepath.Join(home, "copilot-data"), PostgresEnabled: true}
	for _, d := range []string{e.GatewayDir, filepath.Join(e.EngineDir, "db"), e.CopilotDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	e.ContainerRunning = func(context.Context, string) bool { return true }
	e.DockerStream = func(_ context.Context, _ string, argv []string, _ io.Reader, out io.Writer) error {
		for i, a := range argv {
			if a != "-c" || i+1 >= len(argv) {
				continue
			}
			stmt := argv[i+1]
			f.ran = append(f.ran, stmt)
			if f.fail != "" && strings.Contains(stmt, f.fail) {
				return fmt.Errorf("ERROR: refused")
			}
			for prefix, answer := range f.answers {
				if strings.HasPrefix(stmt, prefix) {
					fmt.Fprintln(out, answer)
				}
			}
		}
		return nil
	}
	return e
}

func (f *fakePsql) changes() []string {
	var out []string
	for _, s := range f.ran {
		if !strings.HasPrefix(s, "SELECT") {
			out = append(out, s)
		}
	}
	return out
}

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("SQLite format 3\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestUseFilesAgainSetsEachOwnersRecordAside(t *testing.T) {
	f := &fakePsql{answers: map[string]string{
		"SELECT count(*) FROM pg_tables":                               "12",
		"SELECT 1 FROM pg_namespace WHERE nspname = 'gateway'":         "1",
		"SELECT 1 FROM pg_namespace WHERE nspname = 'gateway_history'": "1",
		"SELECT 1 FROM pg_namespace WHERE nspname = 'engine'":          "1",
	}}
	e := f.env(t)
	touch(t, filepath.Join(e.GatewayDir, "conversations.db"))
	touch(t, filepath.Join(e.GatewayDir, "ai_config.db"))
	touch(t, filepath.Join(e.EngineDir, "db", "fp-agentics.db"))
	found := []LegacyStore{{"gateway", filepath.Join(e.GatewayDir, "conversations.db")}, {"engine", filepath.Join(e.EngineDir, "db", "fp-agentics.db")}}
	copies := DatabaseCopies{EngineTables: 4, GatewayFiles: map[string]bool{"conversations.db": true, "ai_config.db": true}}

	asides, err := UseFilesAgain(context.Background(), e, found, copies)
	if err != nil {
		t.Fatal(err)
	}
	if len(asides) != 3 {
		t.Fatalf("asides = %v", asides)
	}
	changes := f.changes()
	if len(changes) != 3 {
		t.Fatalf("statements: %v", changes)
	}
	for i, schema := range []string{"gateway", "gateway_history", "engine"} {
		owner := schema
		if schema == "gateway_history" {
			owner = "gateway"
		}
		want := "ALTER SCHEMA " + schema + " RENAME TO " + asides[i] + "; CREATE SCHEMA " + schema + " AUTHORIZATION " + owner
		if changes[i] != want || !asideSchemaName.MatchString(asides[i]) {
			t.Errorf("statement %d = %q, want %q", i, changes[i], want)
		}
	}
	// Command Center's file was not among those found: its record is untouched.
	for _, s := range f.ran {
		if strings.Contains(s, "copilot") {
			t.Errorf("copilot was touched: %s", s)
		}
	}
	if got := ComposeServicesOf(found); strings.Join(got, ",") != "ai-gateway,ai-engine" {
		t.Errorf("services = %v", got)
	}
}

// A Gateway file the database copied and that is not there under its own
// name would be left out of the new record.
func TestUseFilesAgainRefusesWhenAGatewayFileIsMissing(t *testing.T) {
	f := &fakePsql{}
	e := f.env(t)
	touch(t, filepath.Join(e.GatewayDir, "conversations.db"))
	found := []LegacyStore{{"gateway", filepath.Join(e.GatewayDir, "conversations.db")}}
	copies := DatabaseCopies{GatewayFiles: map[string]bool{"conversations.db": true, "knowledge.db": true, "ai_config.db": true}}
	_, err := UseFilesAgain(context.Background(), e, found, copies)
	if err == nil || !strings.Contains(err.Error(), "ai_config.db, knowledge.db") {
		t.Fatalf("err = %v", err)
	}
	if len(f.ran) != 0 {
		t.Fatalf("the database was touched: %v", f.ran)
	}
}

func TestAsidesInDatabaseListsOnlyNamesThisCodeGives(t *testing.T) {
	f := &fakePsql{answers: map[string]string{
		"SELECT datname": "falconpulsar_pre_restore_20261204_124033|8388608\nfalconpulsar_pre_restore_mine|5\nfalconpulsar_pre_restore_20261204_124033_2|7",
		"SELECT n.nspname": "engine_pre_restore_20261205_101500|4096\ngateway_history_pre_restore_20261205_101500|0\n" +
			"public_pre_restore_20261205_101500|1\nengine_pre_restore_x|1",
	}}
	got, err := AsidesInDatabase(context.Background(), f.env(t))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, a := range got {
		names = append(names, a.Kind+" "+a.Name)
	}
	want := "database falconpulsar_pre_restore_20261204_124033,database falconpulsar_pre_restore_20261204_124033_2," +
		"schema engine_pre_restore_20261205_101500,schema gateway_history_pre_restore_20261205_101500"
	if strings.Join(names, ",") != want {
		t.Fatalf("got %v", names)
	}
	if got[0].Bytes != 8388608 || got[0].SetAsideAt.Format("2006-01-02 15:04:05") != "2026-12-04 12:40:33" ||
		got[3].SetAsideAt.Format("2006-01-02 15:04") != "2026-12-05 10:15" {
		t.Fatalf("%+v", got)
	}
}

func TestDropAsideInDatabaseRefusesEveryOtherName(t *testing.T) {
	f := &fakePsql{}
	e := f.env(t)
	ctx := context.Background()
	for _, a := range []AsideInDatabase{
		{Kind: "database", Name: "falconpulsar"},
		{Kind: "database", Name: "postgres"},
		{Kind: "database", Name: "falconpulsar_pre_restore_20261204_124033; DROP DATABASE falconpulsar"},
		{Kind: "schema", Name: "engine"},
		{Kind: "schema", Name: "gateway_history"},
		{Kind: "schema", Name: "public_pre_restore_20261204_124033"},
		{Kind: "schema", Name: "falconpulsar_pre_restore_20261204_124033"},
		{Kind: "table", Name: "engine_pre_restore_20261204_124033"},
	} {
		if err := DropAsideInDatabase(ctx, e, a); err == nil {
			t.Errorf("%s %q was dropped", a.Kind, a.Name)
		}
	}
	if len(f.ran) != 0 {
		t.Fatalf("statements reached the database: %v", f.ran)
	}
	if err := DropAsideInDatabase(ctx, e, AsideInDatabase{Kind: "database", Name: "falconpulsar_pre_restore_20261204_124033"}); err != nil {
		t.Fatal(err)
	}
	if err := DropAsideInDatabase(ctx, e, AsideInDatabase{Kind: "schema", Name: "copilot_pre_restore_20261204_124033_2"}); err != nil {
		t.Fatal(err)
	}
	want := "DROP DATABASE falconpulsar_pre_restore_20261204_124033|DROP SCHEMA copilot_pre_restore_20261204_124033_2 CASCADE"
	if strings.Join(f.ran, "|") != want {
		t.Fatalf("ran %v", f.ran)
	}
}
