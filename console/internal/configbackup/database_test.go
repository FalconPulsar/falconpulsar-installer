// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package configbackup

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falconpulsar/falconpulsar-installer/console/internal/api"
	"github.com/falconpulsar/falconpulsar-installer/console/internal/databackup"
)

// fakeDB stands in for the database and for docker in this package's tests.
// No test here may reach a real stack: an import STOPS services and renames
// schemas, and a developer's own stack may be running on the same machine.
type fakeDB struct {
	running   bool
	dumped    []string // schemas a dump returns
	calls     []string
	failLoad  bool
	loaded    string
	stopped   []string
	asideName string
}

func (f *fakeDB) install(t *testing.T) {
	t.Helper()
	old := []any{dumpServiceSchemas, restoreServiceSchemas, setServiceSchemaAside, postgresRunning, stopServices, startServices}
	t.Cleanup(func() {
		dumpServiceSchemas = old[0].(func(context.Context, databackup.Env, io.Writer) ([]string, error))
		restoreServiceSchemas = old[1].(func(context.Context, databackup.Env, io.Reader, []string) ([]string, error))
		setServiceSchemaAside = old[2].(func(context.Context, databackup.Env, string) (string, error))
		postgresRunning = old[3].(func(context.Context, databackup.Env) bool)
		stopServices = old[4].(func(context.Context, databackup.Env, []string) ([]string, error))
		startServices = old[5].(func(context.Context, []string) error)
	})
	dumpServiceSchemas = func(_ context.Context, _ databackup.Env, w io.Writer) ([]string, error) {
		if !f.running {
			return nil, errors.New("falconpulsar-postgres is not running")
		}
		if len(f.dumped) > 0 {
			_, _ = io.WriteString(w, "PGDMP-schemas")
		}
		return f.dumped, nil
	}
	restoreServiceSchemas = func(_ context.Context, _ databackup.Env, r io.Reader, schemas []string) ([]string, error) {
		b, _ := io.ReadAll(r)
		f.loaded = string(b)
		f.calls = append(f.calls, "restore "+strings.Join(schemas, ","))
		if f.failLoad {
			return nil, errors.New("loading the records failed; the previous ones are back in place")
		}
		return []string{"schema engine_pre_restore_x"}, nil
	}
	setServiceSchemaAside = func(_ context.Context, _ databackup.Env, schema string) (string, error) {
		f.calls = append(f.calls, "aside "+schema)
		return f.asideName, nil
	}
	postgresRunning = func(context.Context, databackup.Env) bool { return f.running }
	stopServices = func(_ context.Context, _ databackup.Env, names []string) ([]string, error) {
		f.calls = append(f.calls, "stop "+strings.Join(names, ","))
		f.stopped = names
		return names, nil
	}
	startServices = func(_ context.Context, names []string) error {
		f.calls = append(f.calls, "start "+strings.Join(names, ","))
		return nil
	}
}

// Every test in this package starts with no database and no docker.
func TestMain(m *testing.M) {
	// The end-to-end tests are pointed at a throwaway stack on purpose.
	if os.Getenv("FP_E2E_USER") != "" {
		os.Exit(m.Run())
	}
	dumpServiceSchemas = func(context.Context, databackup.Env, io.Writer) ([]string, error) { return nil, nil }
	restoreServiceSchemas = func(context.Context, databackup.Env, io.Reader, []string) ([]string, error) {
		return nil, errors.New("no database in this test")
	}
	setServiceSchemaAside = func(context.Context, databackup.Env, string) (string, error) {
		return "", errors.New("no database in this test")
	}
	postgresRunning = func(context.Context, databackup.Env) bool { return false }
	stopServices = func(context.Context, databackup.Env, []string) ([]string, error) { return nil, nil }
	startServices = func(context.Context, []string) error { return nil }
	os.Exit(m.Run())
}

func importFixture(t *testing.T, entries map[string]string) (ImportSummary, error) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("FP_HOME", home)
	archive := writeInspectFixture(t, entries, "", FormatVersion)
	return Import(context.Background(), archive, api.New(), "fixture-admin", "fixture-password")
}

func TestImportLoadsTheSchemasWithTheirServicesStopped(t *testing.T) {
	db := &fakeDB{running: true}
	db.install(t)
	sum, err := importFixture(t, map[string]string{
		"manifest.json":                          `{"database_schemas":["engine","copilot"]}`,
		"files/" + databackup.ConfigSchemasEntry: "PGDMP-schemas",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "stop falconpulsar-ai-engine,falconpulsar-copilot|restore engine,copilot|start falconpulsar-ai-engine,falconpulsar-copilot"
	if got := strings.Join(db.calls, "|"); got != want {
		t.Errorf("calls = %s\nwant    %s", got, want)
	}
	if db.loaded != "PGDMP-schemas" {
		t.Errorf("the dump did not reach the database: %q", db.loaded)
	}
	if st := sum.Sections["database"]; st.Errors != 0 || st.Created != 2 {
		t.Errorf("database section = %+v", st)
	}
	if len(sum.SetAside) != 1 || !strings.Contains(sum.HumanReadable(), "engine_pre_restore_x") {
		t.Errorf("what was set aside is not told: %v\n%s", sum.SetAside, sum.HumanReadable())
	}
}

func TestImportRefusesADumpWithNoDatabaseBeforeChangingAnything(t *testing.T) {
	db := &fakeDB{running: false}
	db.install(t)
	home := t.TempDir()
	t.Setenv("FP_HOME", home)
	archive := writeInspectFixture(t, map[string]string{
		"manifest.json":                          `{"database_schemas":["engine"]}`,
		"files/" + databackup.ConfigSchemasEntry: "PGDMP-schemas",
		"files/.env":                             "FP_VERSION=from-the-archive\n",
	}, "", FormatVersion)
	_, err := Import(context.Background(), archive, api.New(), "fixture-admin", "fixture-password")
	if err == nil || !strings.Contains(err.Error(), "database is not running") {
		t.Fatalf("err = %v", err)
	}
	if _, serr := os.Stat(filepath.Join(home, ".env")); !os.IsNotExist(serr) {
		t.Error(".env was written although the import was refused")
	}
	if len(db.calls) != 0 {
		t.Errorf("calls = %v", db.calls)
	}
}

func TestImportRefusesASchemaItDoesNotKnow(t *testing.T) {
	db := &fakeDB{running: true}
	db.install(t)
	for _, manifest := range []string{
		`{"database_schemas":["public"]}`,
		`{"database_schemas":["engine; DROP SCHEMA engine CASCADE"]}`,
		`{"database_schemas":[]}`,
		`{}`,
	} {
		_, err := importFixture(t, map[string]string{
			"manifest.json":                          manifest,
			"files/" + databackup.ConfigSchemasEntry: "PGDMP-schemas",
		})
		if err == nil {
			t.Errorf("manifest %s: accepted", manifest)
		}
		if len(db.calls) != 0 {
			t.Errorf("manifest %s: calls = %v", manifest, db.calls)
		}
	}
}

// A backup from before the move carries the record as a SQLite file. The
// schema in place is set aside, empty, so the service copies the file in.
func TestImportOfAnOlderBackupSetsTheSchemaAside(t *testing.T) {
	db := &fakeDB{running: true, asideName: "engine_pre_restore_y"}
	db.install(t)
	sum, err := importFixture(t, map[string]string{
		"files/db_fp-agentics.db": "an Engine record in SQLite",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "stop falconpulsar-ai-engine|aside engine|start falconpulsar-ai-engine"
	if got := strings.Join(db.calls, "|"); got != want {
		t.Errorf("calls = %s\nwant    %s", got, want)
	}
	if len(sum.SetAside) != 1 || !strings.Contains(sum.SetAside[0], "engine_pre_restore_y") {
		t.Errorf("SetAside = %v", sum.SetAside)
	}
}

// The Gateway kept its configuration in four files. Any one of them in an
// older backup sets its schema aside, once, however many are there.
func TestImportOfAnOlderBackupSetsTheGatewaySchemaAsideOnce(t *testing.T) {
	for _, files := range [][]string{
		{"ai_config.db", "ssr.db", "knowledge.db", "watches.db"},
		{"watches.db"},
	} {
		db := &fakeDB{running: true, asideName: "gateway_pre_restore_z"}
		db.install(t)
		entries := map[string]string{}
		for _, f := range files {
			entries["files/"+f] = "a Gateway store in SQLite"
		}
		if _, err := importFixture(t, entries); err != nil {
			t.Fatal(err)
		}
		want := "stop falconpulsar-ai-gateway|aside gateway|start falconpulsar-ai-gateway"
		if got := strings.Join(db.calls, "|"); got != want {
			t.Errorf("%v: calls = %s\nwant    %s", files, got, want)
		}
	}
}

// Conversations and what the Gateway remembers about each person are history.
// No configuration backup may name their schema, so none can replace it.
func TestTheGatewaysHistoryIsNotAConfigurationSchema(t *testing.T) {
	if _, ok := databackup.KnownServiceSchema("gateway_history"); ok {
		t.Fatal("gateway_history is listed as a configuration schema")
	}
	_, _, err := databaseWork(map[string]*zip.File{})
	if err != nil {
		t.Fatal(err)
	}
}

func TestImportOfAnOlderBackupWithNoDatabaseSaysSo(t *testing.T) {
	db := &fakeDB{running: false}
	db.install(t)
	sum, err := importFixture(t, map[string]string{
		"files/command-center.db": "a Command Center record in SQLite",
	})
	if err != nil {
		t.Fatal(err)
	}
	if st := sum.Sections["database"]; st.Errors != 1 || !strings.Contains(strings.Join(st.ErrorDetails, " "), "will NOT be read") {
		t.Errorf("database section = %+v", st)
	}
	if len(db.calls) != 0 {
		t.Errorf("calls = %v", db.calls)
	}
}

func TestAFailedLoadIsAnErrorAndTheServicesStartAgain(t *testing.T) {
	db := &fakeDB{running: true, failLoad: true}
	db.install(t)
	sum, err := importFixture(t, map[string]string{
		"manifest.json":                          `{"database_schemas":["engine"]}`,
		"files/" + databackup.ConfigSchemasEntry: "PGDMP-schemas",
	})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Sections["database"].Errors != 1 || sum.TotalErrors == 0 {
		t.Errorf("summary = %+v", sum)
	}
	if last := db.calls[len(db.calls)-1]; last != "start falconpulsar-ai-engine" {
		t.Errorf("the service was not started again: %v", db.calls)
	}
	if !strings.Contains(sum.HumanReadable(), "NOT fully restored") {
		t.Error(sum.HumanReadable())
	}
}

func TestInspectWantsTheDumpTheManifestDeclares(t *testing.T) {
	archive := writeInspectFixture(t, map[string]string{
		"manifest.json": `{"database_schemas":["engine"]}`,
	}, "", FormatVersion)
	if _, err := Inspect(archive, "fixture-admin", "fixture-password"); err == nil || !strings.Contains(err.Error(), databackup.ConfigSchemasEntry) {
		t.Fatalf("err = %v", err)
	}
	archive = writeInspectFixture(t, map[string]string{
		"manifest.json":                          `{"database_schemas":["engine"]}`,
		"files/" + databackup.ConfigSchemasEntry: "PGDMP-schemas",
	}, "", FormatVersion)
	res, err := Inspect(archive, "fixture-admin", "fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range res.StackFiles {
		found = found || f.Name == databackup.ConfigSchemasEntry
	}
	if !found {
		t.Errorf("the dump is not listed: %+v", res.StackFiles)
	}
}
