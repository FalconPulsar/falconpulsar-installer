// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package cleanup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/falconpulsar/falconpulsar-installer/console/internal/databackup"
)

var now = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

type rig struct {
	t       *testing.T
	home    string
	w       World
	dropped []string
	asides  []databackup.AsideInDatabase
}

// newRig is a stack folder whose database is running and holds every
// service's record.
func newRig(t *testing.T) *rig {
	t.Helper()
	home := t.TempDir()
	r := &rig{t: t, home: home}
	env := databackup.Env{
		CoreDir: filepath.Join(home, "data"), GatewayDir: filepath.Join(home, "ai-gateway-data"),
		EngineDir: filepath.Join(home, "ai-engine-data"), CopilotDir: filepath.Join(home, "copilot-data"),
		PostgresEnabled: true,
	}
	for _, d := range []string{env.CoreDir, env.GatewayDir, env.EngineDir, env.CopilotDir, filepath.Join(home, "backups")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	held := databackup.DatabaseCopies{EngineTables: 30, CopilotTables: 9, GatewayFiles: map[string]bool{}}
	for _, s := range databackup.LegacyStores(env) {
		if s.Service == "gateway" {
			held.GatewayFiles[filepath.Base(s.Path)] = true
		}
	}
	r.w = World{
		Env: env, Home: home, Now: func() time.Time { return now },
		Copies:          func(context.Context, databackup.Env) (databackup.DatabaseCopies, error) { return held, nil },
		DatabaseRunning: func(context.Context, databackup.Env) bool { return true },
		AsidesInDB: func(context.Context, databackup.Env) ([]databackup.AsideInDatabase, error) {
			return r.asides, nil
		},
		DropInDB: func(_ context.Context, _ databackup.Env, a databackup.AsideInDatabase) error {
			r.dropped = append(r.dropped, a.Kind+" "+a.Name)
			return nil
		},
	}
	return r
}

func (r *rig) file(path string, size int) string {
	r.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), size), 0o600); err != nil {
		r.t.Fatal(err)
	}
	return path
}

// engineStore is the Engine's file, under its own name.
func (r *rig) engineStore() string {
	for _, s := range databackup.LegacyStores(r.w.Env) {
		if s.Service == "engine" {
			return s.Path
		}
	}
	r.t.Fatal("no engine store")
	return ""
}

func (r *rig) find(olderThan time.Duration) map[string]Item {
	r.t.Helper()
	items, err := r.w.Find(context.Background(), olderThan)
	if err != nil {
		r.t.Fatal(err)
	}
	out := map[string]Item{}
	for _, it := range items {
		out[it.Name()] = it
	}
	return out
}

const week = 7 * 24 * time.Hour

func TestAnOldFileWhoseRecordIsInTheDatabaseCanGo(t *testing.T) {
	r := newRig(t)
	old := r.file(r.engineStore()+".migrated-20261204T124033Z", 100)
	wal := r.file(r.engineStore()+".migrated-20261204T124033Z-wal", 10)
	got := r.find(week)
	for _, p := range []string{old, wal} {
		it, ok := got[p]
		if !ok || it.KeepWhy != "" || it.Kind != KindMigrated {
			t.Fatalf("%s: %+v", p, it)
		}
	}
	if got[old].Bytes != 100 || !got[old].When.Equal(time.Date(2026, 12, 4, 12, 40, 33, 0, time.UTC)) {
		t.Fatalf("%+v", got[old])
	}
}

func TestAFileStaysWhenTheDatabaseDoesNotHoldItsRecord(t *testing.T) {
	r := newRig(t)
	old := r.file(r.engineStore()+".migrated-20261204T124033Z", 100)
	r.w.Copies = func(context.Context, databackup.Env) (databackup.DatabaseCopies, error) {
		return databackup.DatabaseCopies{GatewayFiles: map[string]bool{}}, nil
	}
	if why := r.find(0)[old].KeepWhy; !strings.Contains(why, "does not hold") {
		t.Fatalf("KeepWhy = %q", why)
	}
}

func TestAFileStaysWhenTheDatabaseCannotBeAsked(t *testing.T) {
	for name, change := range map[string]func(*rig){
		"not running": func(r *rig) { r.w.DatabaseRunning = func(context.Context, databackup.Env) bool { return false } },
		"no database": func(r *rig) { r.w.Env.PostgresEnabled = false },
		"query fails": func(r *rig) {
			r.w.Copies = func(context.Context, databackup.Env) (databackup.DatabaseCopies, error) {
				return databackup.DatabaseCopies{}, errors.New("connection refused")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			old := r.file(r.engineStore()+".migrated-20261204T124033Z", 100)
			change(r)
			if why := r.find(0)[old].KeepWhy; !strings.Contains(why, "could not be asked") {
				t.Fatalf("KeepWhy = %q", why)
			}
			if n, _, err := r.w.Remove(context.Background(), []Item{r.find(0)[old]}); n != 0 || err != nil {
				t.Fatalf("removed %d, %v", n, err)
			}
			if !exists(old) {
				t.Fatal("the file is gone")
			}
		})
	}
}

// After a rollback across the move the service reads its file again, and the
// renamed copy from the first move is the only other copy of that time.
func TestAFileStaysWhileTheServiceHasAFileUnderItsOwnName(t *testing.T) {
	r := newRig(t)
	old := r.file(r.engineStore()+".migrated-20261204T124033Z", 100)
	r.file(r.engineStore(), 100)
	if why := r.find(0)[old].KeepWhy; !strings.Contains(why, "under its own name again") {
		t.Fatalf("KeepWhy = %q", why)
	}
}

func TestNothingYoungerThanTheAgeGoes(t *testing.T) {
	r := newRig(t)
	young := r.file(r.engineStore()+".migrated-20261218T090000Z", 100)
	backup := r.file(filepath.Join(r.home, "backups", "before-database-20261218T085900Z.tar.gz"), 50)
	aside := r.file(filepath.Join(r.w.Env.GatewayDir, "ai_config.db.pre-restore-20261219-101500"), 20)
	r.asides = []databackup.AsideInDatabase{{Kind: "database", Name: "falconpulsar_pre_restore_20261219_101500", Bytes: 7, SetAsideAt: now.Add(-26 * time.Hour)}}
	got := r.find(week)
	for _, name := range []string{young, backup, aside, "database falconpulsar_pre_restore_20261219_101500"} {
		if why := got[name].KeepWhy; !strings.Contains(why, "less than 7 days") {
			t.Fatalf("%s: KeepWhy = %q", name, why)
		}
	}
	// With no least age, all four may go.
	for name, it := range r.find(0) {
		if it.KeepWhy != "" {
			t.Fatalf("%s stays: %s", name, it.KeepWhy)
		}
	}
}

func TestOnlyNamesOfTheExactFormAreListed(t *testing.T) {
	r := newRig(t)
	for _, p := range []string{
		r.engineStore() + ".migrated-yesterday",
		r.engineStore() + ".migrated-20261204T124033Z.bak",
		filepath.Join(r.home, "backups", "before-database-20261204T124033Z.tar.gz.part"),
		filepath.Join(r.home, "backups", "falconpulsar-backup-20261204-124033.tar.gz"),
		filepath.Join(r.w.Env.GatewayDir, "notes.pre-restore-later"),
	} {
		r.file(p, 5)
	}
	// A link with a good name is not followed or listed.
	target := r.file(filepath.Join(r.home, "elsewhere", "keep.txt"), 5)
	if err := os.Symlink(filepath.Dir(target), r.w.Env.CoreDir+".pre-restore-20261101-000000"); err != nil {
		t.Fatal(err)
	}
	if got := r.find(0); len(got) != 0 {
		t.Fatalf("listed: %v", got)
	}
}

func TestRemoveTakesWhatMayGoAndLeavesTheRest(t *testing.T) {
	r := newRig(t)
	old := r.file(r.engineStore()+".migrated-20261204T124033Z", 100)
	young := r.file(r.engineStore()+".migrated-20261219T124033Z", 100)
	folder := r.w.Env.CoreDir + ".pre-restore-20261201-080000"
	r.file(filepath.Join(folder, "partitions", "p1.fpf"), 300)
	inside := filepath.Join(r.w.Env.EngineDir, ".pre-restore-20261201-080000")
	r.file(filepath.Join(inside, "x"), 30)
	backup := r.file(filepath.Join(r.home, "backups", "before-database-20261204T124000Z.tar.gz"), 50)
	copied := r.file(filepath.Join(r.home, "backups", "files-before-database-20261204T124000Z.tar.gz"), 50)
	plain := r.file(filepath.Join(r.home, "backups", "falconpulsar-backup-20261204-124033.tar.gz"), 50)
	r.asides = []databackup.AsideInDatabase{
		{Kind: "database", Name: "falconpulsar_pre_restore_20261201_080000", Bytes: 1000, SetAsideAt: now.Add(-19 * 24 * time.Hour)},
		{Kind: "schema", Name: "engine_pre_restore_20261219_080000", Bytes: 10, SetAsideAt: now.Add(-28 * time.Hour)},
	}

	var out, errOut bytes.Buffer
	err := r.w.Run(context.Background(), Options{Apply: true, Yes: true, OlderThan: week, Stdout: &out, Stderr: &errOut})
	if err != nil {
		t.Fatal(err, out.String())
	}
	for _, gone := range []string{old, folder, inside, backup, copied} {
		if exists(gone) {
			t.Errorf("%s is still there", gone)
		}
	}
	for _, kept := range []string{young, plain, r.w.Env.CoreDir, r.w.Env.EngineDir} {
		if !exists(kept) {
			t.Errorf("%s is gone", kept)
		}
	}
	if len(r.dropped) != 1 || r.dropped[0] != "database falconpulsar_pre_restore_20261201_080000" {
		t.Errorf("dropped %v", r.dropped)
	}
	if !strings.Contains(out.String(), "Removed 6 (") || !strings.Contains(out.String(), "6 can be removed") ||
		!strings.Contains(out.String(), "2 stay") {
		t.Errorf("output:\n%s", out.String())
	}
}

func TestWithoutApplyNothingIsRemoved(t *testing.T) {
	r := newRig(t)
	old := r.file(r.engineStore()+".migrated-20261204T124033Z", 100)
	r.asides = []databackup.AsideInDatabase{{Kind: "database", Name: "falconpulsar_pre_restore_20261201_080000", SetAsideAt: now.Add(-19 * 24 * time.Hour)}}
	var out bytes.Buffer
	if err := r.w.Run(context.Background(), Options{OlderThan: week, Stdout: &out, Stderr: &out}); err != nil {
		t.Fatal(err)
	}
	if !exists(old) || len(r.dropped) != 0 || !strings.Contains(out.String(), "Nothing was removed. Run fp cleanup --apply") {
		t.Fatalf("dropped %v\n%s", r.dropped, out.String())
	}
}

func TestApplyAsksAndTakesNoForAnAnswer(t *testing.T) {
	r := newRig(t)
	old := r.file(r.engineStore()+".migrated-20261204T124033Z", 100)
	var out bytes.Buffer
	// Not a terminal and no --yes: refuse.
	if err := r.w.Run(context.Background(), Options{Apply: true, OlderThan: week, Stdout: &out, Stderr: &out}); err == nil {
		t.Fatal("ran without a terminal or --yes")
	}
	err := r.w.Run(context.Background(), Options{Apply: true, Interactive: true, Stdin: strings.NewReader("\n"), OlderThan: week, Stdout: &out, Stderr: &out})
	if err != nil || !exists(old) {
		t.Fatalf("Enter removed the file (%v)", err)
	}
	err = r.w.Run(context.Background(), Options{Apply: true, Interactive: true, Stdin: strings.NewReader("y\n"), OlderThan: week, Stdout: &out, Stderr: &out})
	if err != nil || exists(old) {
		t.Fatalf("y did not remove the file (%v)", err)
	}
}

func TestAnInterruptedRollbackStopsTheCleanup(t *testing.T) {
	r := newRig(t)
	old := r.file(r.engineStore()+".migrated-20261204T124033Z", 100)
	r.file(filepath.Join(r.home, "rollback", "IN_PROGRESS"), 1)
	var out bytes.Buffer
	err := r.w.Run(context.Background(), Options{Apply: true, Yes: true, Stdout: &out, Stderr: &out})
	if err == nil || !strings.Contains(err.Error(), "fp rollback first") || !exists(old) {
		t.Fatalf("err = %v", err)
	}
}

// Remove checks the path again: an item made by hand does not get through.
func TestRemoveRefusesAPathOfAnotherForm(t *testing.T) {
	r := newRig(t)
	other := r.file(filepath.Join(r.w.Env.CoreDir, "partitions", "p1.fpf"), 10)
	n, _, err := r.w.Remove(context.Background(), []Item{{Kind: KindAside, Path: other}, {Kind: KindAside, Path: r.w.Env.CoreDir}})
	if err == nil || n != 0 || !exists(other) {
		t.Fatalf("removed %d, err %v", n, err)
	}
}

func TestParseAge(t *testing.T) {
	for in, want := range map[string]time.Duration{"7d": week, "0": 0, "36h": 36 * time.Hour, "0d": 0} {
		if got, err := ParseAge(in); err != nil || got != want {
			t.Errorf("ParseAge(%q) = %v, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "week", "-3d", "7 d", "1.5d", "-2h"} {
		if _, err := ParseAge(in); err == nil {
			t.Errorf("ParseAge(%q) passed", in)
		}
	}
}
