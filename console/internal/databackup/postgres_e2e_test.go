// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

//go:build e2epg

package databackup

// End-to-end test of the database's backup and restore against a REAL
// falconpulsar-postgres container, started from shared/compose.yml with the
// "postgres" profile (any project name). It needs nothing else of the stack:
//
//	go test -tags e2epg -run TestPostgresE2E -count=1 ./internal/databackup/
//
// It writes to the database it finds, and leaves databases named
// falconpulsar_pre_restore_* behind: run it against a throwaway volume only.

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPostgresE2E(t *testing.T) {
	ctx := context.Background()
	e := fakeStack(t)
	e.PostgresEnabled = true
	e.ContainerRunning = func(ctx context.Context, name string) bool {
		return name == postgresContainer && realContainerRunning(ctx, name)
	}
	e.postgresDefaults()
	sql := func(db string, stmts ...string) string {
		t.Helper()
		out, err := e.psql(ctx, db, stmts...)
		if err != nil {
			t.Fatalf("psql %v: %v", stmts, err)
		}
		return out
	}
	// As a service would: its own login's rights, on the socket as postgres
	// with SET ROLE (the password path is the image's own test).
	as := func(role, stmt string) (string, error) {
		return e.psql(ctx, postgresDB, "SET ROLE "+role, stmt)
	}

	sql(postgresDB,
		"DROP TABLE IF EXISTS gateway.docs, engine.runs, engine.added_later",
		"CREATE TABLE gateway.docs(id int PRIMARY KEY, body text, e vector(3))",
		"ALTER TABLE gateway.docs OWNER TO gateway",
		"INSERT INTO gateway.docs VALUES (1,'one','[1,0,0]'),(2,'two','[0,1,0]')",
		"CREATE INDEX ON gateway.docs USING hnsw (e vector_cosine_ops)",
		"CREATE TABLE engine.runs(id int PRIMARY KEY, note text)",
		"ALTER TABLE engine.runs OWNER TO engine",
		"INSERT INTO engine.runs SELECT g, 'run '||g FROM generate_series(1,5000) g",
	)

	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	man, err := Backup(ctx, e, archive, BackupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if man.Semantics[postgresService] == "" {
		t.Fatalf("manifest has no database: %+v", man)
	}
	st, _ := os.Stat(archive)
	t.Logf("archive: %d bytes, services %v", st.Size(), man.Services)

	// Damage after the backup: rows lost, a row changed, a table added.
	sql(postgresDB,
		"DELETE FROM engine.runs WHERE id > 10",
		"UPDATE gateway.docs SET body = 'changed' WHERE id = 1",
		"CREATE TABLE engine.added_later(i int)",
	)

	aside, err := RestorePostgres(ctx, e, archive)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("set aside: %s", aside)

	if got := sql(postgresDB, "SELECT count(*) FROM engine.runs"); got != "5000" {
		t.Errorf("engine.runs has %s rows, want 5000", got)
	}
	if got := sql(postgresDB, "SELECT body FROM gateway.docs WHERE id = 1"); got != "one" {
		t.Errorf("gateway.docs row 1 = %q, want the backed-up value", got)
	}
	if got := sql(postgresDB, "SELECT to_regclass('engine.added_later') IS NULL"); got != "t" {
		t.Errorf("a table made after the backup survived the restore")
	}
	if got := sql(postgresDB, "SELECT id FROM gateway.docs ORDER BY e <=> '[0.9,0.1,0]' LIMIT 1"); got != "1" {
		t.Errorf("vector search after restore = %q", got)
	}
	if got := sql(postgresDB, "SELECT count(*) FROM pg_indexes WHERE schemaname='gateway' AND indexdef LIKE '%hnsw%'"); got != "1" {
		t.Errorf("the vector index did not come back")
	}
	// What the image set up for each service must be in the restored database.
	if got := sql(postgresDB, "SELECT has_database_privilege('gateway','"+postgresDB+"','CONNECT'), has_database_privilege('public','"+postgresDB+"','CONNECT')"); got != "t|f" {
		t.Errorf("connect rights after restore = %q, want t|f", got)
	}
	if got := sql("postgres", "SELECT count(*) FROM pg_db_role_setting s JOIN pg_database d ON d.oid = s.setdatabase WHERE d.datname = '"+postgresDB+"' AND s.setconfig::text LIKE '%search_path%'"); got != "3" {
		t.Errorf("%s services have their search_path in the restored database, want 3", got)
	}
	if out, err := as("gateway", "SELECT count(*) FROM engine.runs"); err == nil {
		t.Errorf("gateway reads engine.runs after the restore: %s", out)
	}
	if out, err := as("engine", "INSERT INTO engine.runs VALUES (5001,'after') RETURNING id"); err != nil || !strings.Contains(out, "5001") {
		t.Errorf("engine cannot write its own table after the restore: %q %v", out, err)
	}
	// The old database is kept, closed.
	if got := sql("postgres", "SELECT count(*) FROM pg_database WHERE datname LIKE '"+postgresDB+"_pre_restore_%' AND NOT datallowconn"); got == "0" {
		t.Errorf("no closed pre-restore database was kept")
	}

	// A dump that does not load: the database in place must survive it.
	bad := filepath.Join(t.TempDir(), "bad.tar.gz")
	e2 := e
	e2.DockerStream = func(ctx context.Context, c string, argv []string, in io.Reader, out io.Writer) error {
		if argv[0] == "pg_dump" {
			_, _ = out.Write([]byte("this is not a dump"))
			return nil
		}
		return realDockerStream(ctx, c, argv, in, out)
	}
	if _, err := Backup(ctx, e2, bad, BackupOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := RestorePostgres(ctx, e, bad); err == nil || !strings.Contains(err.Error(), "back in place") {
		t.Fatalf("a broken dump: err = %v", err)
	} else {
		t.Logf("broken dump refused: %v", err)
	}
	if got := sql(postgresDB, "SELECT count(*) FROM engine.runs"); got != "5001" {
		t.Errorf("after a failed restore engine.runs has %s rows, want 5001", got)
	}
	if got := sql("postgres", "SELECT datallowconn FROM pg_database WHERE datname = '"+postgresDB+"'"); got != "t" {
		t.Errorf("after a failed restore the database is closed to connections")
	}
}
