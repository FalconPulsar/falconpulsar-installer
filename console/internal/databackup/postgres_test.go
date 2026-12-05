// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package databackup

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// pgStack is fakeStack with a database container that answers DockerStream.
// calls records every command sent to it; fail makes a command whose argv
// contains that text return an error.
type pgStack struct {
	Env
	calls   []string
	loaded  string // what pg_restore was fed
	fail    string
	running bool
	dbThere string // psql's answer to "does the database exist"
}

func newPGStack(t *testing.T) *pgStack {
	t.Helper()
	s := &pgStack{Env: fakeStack(t), running: true, dbThere: "1"}
	s.PostgresEnabled = true
	s.ContainerRunning = func(_ context.Context, name string) bool {
		return name == postgresContainer && s.running
	}
	s.DockerStream = func(_ context.Context, container string, argv []string, stdin io.Reader, stdout io.Writer) error {
		if container != postgresContainer {
			t.Fatalf("stream to %s", container)
		}
		line := strings.Join(argv, " ")
		s.calls = append(s.calls, line)
		if s.fail != "" && strings.Contains(line, s.fail) {
			return errors.New("simulated failure")
		}
		switch argv[0] {
		case "pg_dump":
			_, _ = io.WriteString(stdout, "PGDMP-the-dump")
		case "pg_restore":
			b, _ := io.ReadAll(stdin)
			s.loaded = string(b)
		case "psql":
			if strings.Contains(line, "datname = '"+postgresDB+"'") {
				_, _ = io.WriteString(stdout, s.dbThere+"\n")
			}
		}
		return nil
	}
	return s
}

func (s *pgStack) called(text string) bool {
	for _, c := range s.calls {
		if strings.Contains(c, text) {
			return true
		}
	}
	return false
}

func TestBackupIncludesTheDatabaseDump(t *testing.T) {
	s := newPGStack(t)
	out := filepath.Join(t.TempDir(), "b.tar.gz")
	man, err := Backup(context.Background(), s.Env, out, BackupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got := entries(t, out)
	if got[postgresArcPath] != "PGDMP-the-dump" {
		t.Fatalf("archive entry %s = %q", postgresArcPath, got[postgresArcPath])
	}
	if man.Semantics[postgresService] != postgresSemantics {
		t.Errorf("manifest semantics = %q", man.Semantics[postgresService])
	}
	found := false
	for _, svc := range man.Services {
		found = found || svc == postgresService
	}
	if !found {
		t.Errorf("manifest services %v lack %s", man.Services, postgresService)
	}
	// No temporary dump left beside the archive.
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(out), ".fp-pgdump-*"))
	if len(left) != 0 {
		t.Errorf("temporary dump left behind: %v", left)
	}
}

// A database that is switched on but down must stop the backup: an archive
// written without it would look complete and restore an empty database.
func TestBackupRefusesWhenTheDatabaseIsOnButDown(t *testing.T) {
	s := newPGStack(t)
	s.running = false
	out := filepath.Join(t.TempDir(), "b.tar.gz")
	_, err := Backup(context.Background(), s.Env, out, BackupOptions{})
	if !errors.Is(err, ErrPostgresNotRunning) {
		t.Fatalf("err = %v, want ErrPostgresNotRunning", err)
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Errorf("an archive was written without the database")
	}
}

func TestBackupWithoutADatabaseIsUnchanged(t *testing.T) {
	s := newPGStack(t)
	s.running, s.PostgresEnabled = false, false
	out := filepath.Join(t.TempDir(), "b.tar.gz")
	man, err := Backup(context.Background(), s.Env, out, BackupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := entries(t, out)[postgresArcPath]; ok {
		t.Errorf("archive holds a dump on a stack without a database")
	}
	for _, svc := range man.Services {
		if svc == postgresService {
			t.Errorf("manifest lists the database")
		}
	}
}

func backedUp(t *testing.T, s *pgStack) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := Backup(context.Background(), s.Env, out, BackupOptions{}); err != nil {
		t.Fatal(err)
	}
	s.calls = nil
	return out
}

func TestRestoreSetsTheOldDatabaseAsideAndLoadsTheDump(t *testing.T) {
	s := newPGStack(t)
	archive := backedUp(t, s)
	aside, err := RestorePostgres(context.Background(), s.Env, archive)
	if err != nil {
		t.Fatal(err)
	}
	if s.loaded != "PGDMP-the-dump" {
		t.Errorf("pg_restore was fed %q", s.loaded)
	}
	if !strings.Contains(aside, "falconpulsar_pre_restore_") {
		t.Errorf("aside = %q", aside)
	}
	for _, want := range []string{"ALLOW_CONNECTIONS false", "RENAME TO falconpulsar_pre_restore_", "pg_restore --create --exit-on-error"} {
		if !s.called(want) {
			t.Errorf("no command contained %q; calls: %v", want, s.calls)
		}
	}
	if s.called("DROP DATABASE") {
		t.Errorf("a successful restore dropped a database: %v", s.calls)
	}
}

func TestRestoreIntoAnEmptyServerSetsNothingAside(t *testing.T) {
	s := newPGStack(t)
	archive := backedUp(t, s)
	s.dbThere = ""
	aside, err := RestorePostgres(context.Background(), s.Env, archive)
	if err != nil || aside != "" {
		t.Fatalf("aside = %q, err = %v", aside, err)
	}
	if s.called("RENAME TO") {
		t.Errorf("renamed a database that is not there: %v", s.calls)
	}
}

// A dump that does not load must leave the previous database in place, open,
// under its own name.
func TestRestorePutsTheOldDatabaseBackWhenTheDumpFails(t *testing.T) {
	s := newPGStack(t)
	archive := backedUp(t, s)
	s.fail = "pg_restore"
	_, err := RestorePostgres(context.Background(), s.Env, archive)
	if err == nil || !strings.Contains(err.Error(), "back in place") {
		t.Fatalf("err = %v", err)
	}
	last := s.calls[len(s.calls)-1]
	for _, want := range []string{"DROP DATABASE IF EXISTS falconpulsar WITH (FORCE)", "RENAME TO falconpulsar", "ALLOW_CONNECTIONS true"} {
		if !strings.Contains(last, want) {
			t.Errorf("undo %q lacks %q", last, want)
		}
	}
}

func TestRestoreRefusesAnArchiveWithoutADump(t *testing.T) {
	s := newPGStack(t)
	s.running, s.PostgresEnabled = false, false
	archive := backedUp(t, s)
	s.running = true
	if _, err := RestorePostgres(context.Background(), s.Env, archive); !errors.Is(err, ErrNoPostgresInArchive) {
		t.Fatalf("err = %v", err)
	}
	if len(s.calls) != 0 {
		t.Errorf("touched the database for an archive without a dump: %v", s.calls)
	}
}

// The file restore must pass over the dump: it is not a file of any service
// directory.
func TestFileRestoreIgnoresTheDump(t *testing.T) {
	s := newPGStack(t)
	archive := backedUp(t, s)
	if _, err := Restore(context.Background(), s.Env, archive, RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{s.Home, s.CoreDir, s.GatewayDir, s.EngineDir, s.CopilotDir} {
		if _, err := os.Stat(filepath.Join(root, "falconpulsar.dump")); err == nil {
			t.Errorf("the dump was written into %s", root)
		}
	}
	if len(s.calls) != 0 {
		t.Errorf("the file restore ran database commands: %v", s.calls)
	}
}

// A stack from before the database has no database passwords in its .env:
// its backup must not wait for a database that was never there. The backup
// an upgrade takes before it adds the database runs on such a stack.
func TestLoadEnvKnowsAStackWithoutTheDatabase(t *testing.T) {
	for _, test := range []struct {
		name, env string
		want      bool
	}{
		{"before the database", "FP_VERSION=1\n", false},
		{"an empty password", "FP_PG_ADMIN_PASSWORD=\n", false},
		{"with the database", "FP_PG_ADMIN_PASSWORD=abc\n", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			if err := os.WriteFile(filepath.Join(home, ".env"), []byte(test.env), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := LoadEnv(home).PostgresEnabled; got != test.want {
				t.Fatalf("PostgresEnabled = %v, want %v", got, test.want)
			}
		})
	}
}
