// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package rollback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/falconpulsar/falconpulsar-installer/console/internal/databackup"
)

const (
	imgA = "sha256:aaaa"
	imgB = "sha256:bbbb"
)

// fake is a Docker daemon and a stack directory, small enough to hold the rules
// a rollback depends on: a stopped container still exists, and `up` creates each
// service's container from whatever its ref points at.
type fake struct {
	t          *testing.T
	home       string
	images     map[string]string // ref -> image ID
	containers map[string]string // name -> image ID
	events     []string
	restoreErr error
	// onRestore lets a test look at the world while the data is being placed.
	onRestore func()
	unhealthy bool
	// withDB gives the stack a database: a service, a dump in the archive and
	// its passwords in .env.
	withDB       bool
	dbUnhealthy  bool
	restoreDBErr error
	// onRestoreDB lets a test look at the world while the dump is loaded.
	onRestoreDB func()
}

func newFake(t *testing.T) (*fake, world) {
	t.Helper()
	home := t.TempDir()
	f := &fake{
		t: t, home: home,
		images:     map[string]string{"reg/core:latest": imgA, "reg/ui:latest": imgA + "u"},
		containers: map[string]string{"falconpulsar-core": imgA, "falconpulsar-ui": imgA + "u"},
	}
	f.write(composeFile, "old compose")
	f.write(envFile, "FP_DATA_DIR="+filepath.Join(home, "data")+"\nFP_SECRET=old\n")
	f.write("nginx.conf", "old nginx")
	w := world{
		home: home, stdout: io.Discard, stderr: io.Discard,
		docker: f.docker, compose: f.composeRun, composeOutput: f.composeOut,
		logsTo:  func(_ context.Context, _, path string) error { return os.WriteFile(path, []byte("log"), 0o600) },
		backup:  f.backup,
		restore: f.restore,
		inspect: func(archive string) (databackup.ArchiveInfo, error) {
			if _, err := os.Stat(archive); err != nil {
				return databackup.ArchiveInfo{}, err
			}
			services := []string{"gateway", "core", "config"}
			if f.withDB {
				services = append(services, "postgres")
			}
			return databackup.ArchiveInfo{
				Manifest:     databackup.Manifest{Services: services, CreatedAt: "then"},
				ServiceBytes: map[string]int64{"gateway": 1, "core": 1},
			}, nil
		},
		loadEnv: func(h string) databackup.Env {
			return databackup.Env{Home: h, CoreDir: filepath.Join(h, "data"), PostgresEnabled: f.withDB}
		},
		restoreDB: func(context.Context, databackup.Env, string) (string, error) {
			f.log("restore database")
			if f.onRestoreDB != nil {
				f.onRestoreDB()
			}
			return "falconpulsar_pre_restore_x", f.restoreDBErr
		},
		waitDB:     func(context.Context, time.Duration) bool { return !f.dbUnhealthy },
		free:       func(string) (int64, error) { return 1 << 50, nil },
		markCore:   func(databackup.Env) (string, error) { return "marker", nil },
		unmarkCore: func(databackup.Env, string) {},
		verifyCore: func(context.Context, databackup.Env, string, io.Writer) error { return nil },
		setEnv:     func(string, string) error { return nil },
		profiles:   func() []string { return []string{"--profile", "ai"} },
		now:        time.Now,
		sleep:      func(context.Context, time.Duration) {},
	}
	return f, w
}

func (f *fake) write(name, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.home, name), []byte(content), 0o640); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fake) read(name string) string {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join(f.home, name))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

func (f *fake) log(format string, args ...any) {
	f.events = append(f.events, fmt.Sprintf(format, args...))
}

func (f *fake) composeExists() bool {
	_, err := os.Stat(filepath.Join(f.home, composeFile))
	return err == nil
}

func (f *fake) docker(_ context.Context, args ...string) (string, error) {
	switch {
	case args[0] == "container" && args[1] == "inspect":
		name := args[len(args)-1]
		id, ok := f.containers[name]
		if !ok {
			return "", errors.New("no such container")
		}
		if strings.Contains(args[3], "State.Status") {
			if f.unhealthy {
				return "running unhealthy", nil
			}
			return "running healthy", nil
		}
		if strings.Contains(args[3], "Labels") {
			return "v-of-" + id, nil
		}
		return id, nil
	case args[0] == "image" && args[1] == "inspect":
		ref := args[len(args)-1]
		id, ok := f.images[ref]
		if !ok {
			if strings.HasPrefix(ref, "sha256:") {
				if strings.Contains(args[3], "len .RepoTags") {
					for _, known := range f.images {
						if known == ref {
							return "1", nil
						}
					}
					return "0", nil
				}
				return "label|[]|100", nil
			}
			return "", errors.New("no such image")
		}
		if strings.Contains(args[3], "Labels") {
			return "label|[]|100", nil
		}
		return id, nil
	case args[0] == "image" && args[1] == "rm":
		f.log("rmi %s", args[2])
		delete(f.images, args[2])
		return "", nil
	case args[0] == "tag":
		id := args[1]
		if known, ok := f.images[args[1]]; ok {
			id = known
		}
		f.images[args[2]] = id
		f.log("tag %s", args[2])
		return "", nil
	case args[0] == "stop":
		f.log("stop %s", args[len(args)-1])
		return "", nil
	case args[0] == "rm":
		f.log("rm %s", args[len(args)-1])
		delete(f.containers, args[len(args)-1])
		return "", nil
	case args[0] == "run":
		return "Filesystem 1024-blocks Used Available\nov 100 1 99999999999 1% /\n", nil
	}
	return "", fmt.Errorf("unexpected docker %v", args)
}

func (f *fake) composeOut(_ context.Context, _ []string, args ...string) (string, error) {
	if f.withDB {
		return `{"services":{
		"core":{"image":"reg/core:latest","container_name":"falconpulsar-core"},
		"postgres":{"image":"reg/postgres:latest","container_name":"falconpulsar-postgres"},
		"ui":{"image":"reg/ui:latest","container_name":"falconpulsar-ui"}}}`, nil
	}
	return `{"services":{
		"core":{"image":"reg/core:latest","container_name":"falconpulsar-core"},
		"ui":{"image":"reg/ui:latest","container_name":"falconpulsar-ui"}}}`, nil
}

func (f *fake) composeRun(_ context.Context, _, _ io.Writer, _ []string, args ...string) error {
	f.log("compose %s", strings.Join(args, " "))
	if args[0] == "-f" {
		// The database alone, from a compose file that is not on its path.
		if _, err := os.Stat(args[1]); err != nil {
			return err
		}
		if strings.Join(args[2:], " ") != "--project-directory "+f.home+" up -d --no-deps postgres" {
			return fmt.Errorf("unexpected compose %v", args)
		}
		f.containers["falconpulsar-postgres"] = f.images["reg/postgres:latest"]
		return nil
	}
	switch args[0] {
	case "up":
		if !f.composeExists() {
			return errors.New("no configuration file provided")
		}
		f.containers["falconpulsar-core"] = f.images["reg/core:latest"]
		f.containers["falconpulsar-ui"] = f.images["reg/ui:latest"]
		if f.withDB {
			f.containers["falconpulsar-postgres"] = f.images["reg/postgres:latest"]
		}
	case "rm":
		f.containers = map[string]string{}
	}
	return nil
}

func (f *fake) backup(_ context.Context, _ databackup.Env, out string, _ databackup.BackupOptions) (databackup.Manifest, error) {
	f.log("backup")
	return databackup.Manifest{Services: []string{"gateway", "core", "config"}, CreatedAt: "then"}, os.WriteFile(out, []byte("archive"), 0o600)
}

func (f *fake) restore(context.Context, databackup.Env, string, databackup.RestoreOptions) ([]string, error) {
	f.log("restore")
	if f.onRestore != nil {
		f.onRestore()
	}
	if f.restoreErr != nil {
		return nil, f.restoreErr
	}
	return []string{"/aside"}, nil
}

// update stands for what `fp update --apply` does to the stack: the pull moves
// the refs, up recreates, and the product-managed files change.
func (f *fake) update() {
	f.images["reg/core:latest"] = imgB
	f.images["reg/ui:latest"] = imgB + "u"
	f.containers["falconpulsar-core"] = imgB
	f.containers["falconpulsar-ui"] = imgB + "u"
	f.write(composeFile, "new compose")
	f.write(envFile, "FP_DATA_DIR="+filepath.Join(f.home, "data")+"\nFP_SECRET=new\n")
}

func capturedAndUpdated(t *testing.T) (*fake, world, *Point) {
	t.Helper()
	f, w := newFake(t)
	p, err := w.capture(context.Background(), ApplyOptions{}, ScopeFull)
	if err != nil {
		t.Fatal(err)
	}
	f.update()
	if err := w.settle(context.Background(), p, nil); err != nil {
		t.Fatal(err)
	}
	f.events = nil
	return f, w, p
}

func index(events []string, want string) int {
	for i, e := range events {
		if e == want {
			return i
		}
	}
	return -1
}

func TestCaptureKeepsImagesAndStackBeforeTheUpdate(t *testing.T) {
	f, w := newFake(t)
	p, err := w.capture(context.Background(), ApplyOptions{}, ScopeFull)
	if err != nil {
		t.Fatal(err)
	}
	if p.State != StateArmed {
		t.Fatalf("state = %s", p.State)
	}
	for _, s := range p.Services {
		if f.images[s.KeepTag] != s.ImageID {
			t.Errorf("%s does not name %s", s.KeepTag, s.ImageID)
		}
	}
	kept, err := os.ReadFile(filepath.Join(p.dir, stackDir, composeFile))
	if err != nil || string(kept) != "old compose" {
		t.Errorf("compose.yml kept as %q, %v", kept, err)
	}
	if st, err := os.Stat(filepath.Join(p.dir, stackDir, envFile)); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf(".env copy: %v, %v", st, err)
	}
	if rec := findStack(p, envFile); rec == nil || rec.Mode != 0o640 {
		t.Errorf(".env's own mode was not recorded: %+v", rec)
	}
	if p.Data == nil || p.Data.Archive != filepath.Join(p.dir, archiveName) {
		t.Errorf("data = %+v", p.Data)
	}
}

func findStack(p *Point, name string) *StackFile {
	for i := range p.Stack {
		if p.Stack[i].Name == name {
			return &p.Stack[i]
		}
	}
	return nil
}

func TestFailedBackupLeavesNothingAndStopsTheUpdate(t *testing.T) {
	f, w := newFake(t)
	w.backup = func(context.Context, databackup.Env, string, databackup.BackupOptions) (databackup.Manifest, error) {
		return databackup.Manifest{}, errors.New("disk on fire")
	}
	if _, err := w.capture(context.Background(), ApplyOptions{}, ScopeFull); err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("err = %v", err)
	}
	for ref := range f.images {
		if strings.Contains(ref, TagPrefix) {
			t.Errorf("%s left behind", ref)
		}
	}
	if all, _ := w.points(); len(all) != 0 {
		t.Errorf("%d point(s) left behind", len(all))
	}
}

func TestCoreNotCapturedStopsTheUpdate(t *testing.T) {
	_, w := newFake(t)
	w.backup = func(_ context.Context, _ databackup.Env, out string, _ databackup.BackupOptions) (databackup.Manifest, error) {
		_ = os.WriteFile(out, []byte("partial"), 0o600)
		return databackup.Manifest{}, &databackup.CoreNotCapturedError{Reason: "no backup key"}
	}
	_, err := w.capture(context.Background(), ApplyOptions{}, ScopeFull)
	if err == nil || !strings.Contains(err.Error(), "no backup key") || !strings.Contains(err.Error(), "--no-backup") {
		t.Fatalf("err = %v", err)
	}
}

func TestSettleDropsAPointThatChangedNothing(t *testing.T) {
	f, w := newFake(t)
	older, err := w.capture(context.Background(), ApplyOptions{}, ScopeFull)
	if err != nil {
		t.Fatal(err)
	}
	older.State = StateApplied
	_ = older.save()
	// A second capture in the same second would collide; the stamp is the clock.
	w.now = func() time.Time { return time.Now().Add(time.Hour) }
	p, err := w.capture(context.Background(), ApplyOptions{}, ScopeFull)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.settle(context.Background(), p, nil); err != nil {
		t.Fatal(err)
	}
	all, _ := w.points()
	if len(all) != 1 || all[0].Stamp != older.Stamp {
		t.Fatalf("points = %+v", all)
	}
	for _, s := range older.Services {
		if _, ok := f.images[s.KeepTag]; !ok {
			t.Errorf("the older point lost %s", s.KeepTag)
		}
	}
}

func TestSettleReplacesTheOlderPointOnlyWhenHealthy(t *testing.T) {
	f, w := newFake(t)
	older, _ := w.capture(context.Background(), ApplyOptions{}, ScopeFull)
	w.now = func() time.Time { return time.Now().Add(time.Hour) }
	p, err := w.capture(context.Background(), ApplyOptions{}, ScopeFull)
	if err != nil {
		t.Fatal(err)
	}
	f.update()
	f.unhealthy = true
	if err := w.settle(context.Background(), p, nil); err == nil {
		t.Fatal("an unhealthy stack settled as a success")
	}
	if all, _ := w.points(); len(all) != 2 {
		t.Fatalf("an unhealthy update removed the older point: %d left", len(all))
	}
	reloaded, _ := w.newest(p.Stamp)
	if reloaded.State != StateUpdateFailed {
		t.Errorf("state = %s", reloaded.State)
	}

	f.unhealthy = false
	if err := w.settle(context.Background(), p, nil); err != nil {
		t.Fatal(err)
	}
	all, _ := w.points()
	if len(all) != 1 || all[0].Stamp != p.Stamp {
		t.Fatalf("points = %+v", all)
	}
	if _, ok := f.images[older.Services[0].KeepTag]; ok {
		t.Errorf("the older point's tag stayed")
	}
}

// The heart of it: nothing can run on the data while it is placed, and only the
// older software can run on it afterwards.
func TestRollbackOrderFencesTheNewSoftwareOut(t *testing.T) {
	f, w, p := capturedAndUpdated(t)
	sawRestore := false
	f.onRestore = func() {
		sawRestore = true
		if len(f.containers) != 0 {
			t.Errorf("containers exist while the data is placed: %v", f.containers)
		}
		if f.composeExists() {
			t.Error("compose.yml is on its path while the data is placed")
		}
		if _, err := os.Stat(guardPath(f.home)); err != nil {
			t.Errorf("no guard while the data is placed: %v", err)
		}
		if got := f.read(envFile); !strings.Contains(got, "FP_SECRET=old") {
			t.Errorf(".env while the data is placed = %q", got)
		}
		if got := f.images["reg/core:latest"]; got != imgA {
			t.Errorf("the ref points at %s while the data is placed", got)
		}
	}
	if err := w.returnTo(context.Background(), ReturnOptions{Yes: true}); err != nil {
		t.Fatal(err)
	}
	if !sawRestore {
		t.Fatal("the data was not placed")
	}
	// Only Core gets the long stop: a service that ignores SIGTERM must not hold
	// a rollback for three minutes.
	stopOthers, stopAll := index(f.events, "compose stop -t 20 core"), index(f.events, "compose stop -t 180")
	if stopOthers >= 0 {
		t.Errorf("Core was given the short stop: %v", f.events)
	}
	if index(f.events, "compose stop -t 20 ui") < 0 || stopAll < 0 || index(f.events, "compose stop -t 20 ui") > stopAll {
		t.Errorf("the others do not stop first, briefly: %v", f.events)
	}
	restoreAt, upAt := index(f.events, "restore"), index(f.events, "compose up -d")
	if restoreAt < 0 || upAt < restoreAt {
		t.Fatalf("up before restore: %v", f.events)
	}
	if strings.Count(strings.Join(f.events, "\n"), "compose up -d") != 1 {
		t.Fatalf("started more than once: %v", f.events)
	}
	if f.containers["falconpulsar-core"] != imgA || f.containers["falconpulsar-ui"] != imgA+"u" {
		t.Errorf("running %v", f.containers)
	}
	if got := f.read(composeFile); got != "old compose" {
		t.Errorf("compose.yml = %q", got)
	}
	if got := f.read(envFile); !strings.Contains(got, "FP_SECRET=old") {
		t.Errorf(".env = %q", got)
	}
	if _, err := os.Stat(guardPath(f.home)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("guard left behind: %v", err)
	}
	// What the rollback replaced is kept, not deleted.
	asides, _ := filepath.Glob(filepath.Join(p.dir, "replaced-*", composeFile))
	if len(asides) != 1 {
		t.Fatalf("replaced compose.yml: %v", asides)
	}
	if b, _ := os.ReadFile(asides[0]); string(b) != "new compose" {
		t.Errorf("replaced compose.yml holds %q", b)
	}
	// The displaced image is removed last, only once the older one is healthy.
	if rmi := index(f.events, "rmi "+imgB); rmi >= 0 && rmi < upAt {
		t.Errorf("the newer image was removed before the older one started: %v", f.events)
	}
}

func TestInterruptedRollbackLeavesNothingStartableAndFinishesOnRerun(t *testing.T) {
	f, w, _ := capturedAndUpdated(t)
	f.restoreErr = errors.New("killed")
	err := w.returnTo(context.Background(), ReturnOptions{Yes: true})
	if err == nil || !strings.Contains(err.Error(), "run fp rollback again") {
		t.Fatalf("err = %v", err)
	}
	if f.composeExists() {
		t.Error("compose.yml is back although the data is not placed")
	}
	if len(f.containers) != 0 {
		t.Errorf("containers exist: %v", f.containers)
	}
	if j, _ := readGuard(f.home); j == nil || j.Phase != phaseData {
		t.Fatalf("guard = %+v", j)
	}
	if e := f.composeRun(context.Background(), nil, nil, nil, "up", "-d"); e == nil {
		t.Error("compose up worked during an unfinished rollback")
	}

	f.restoreErr = nil
	f.events = nil
	if err := w.returnTo(context.Background(), ReturnOptions{Yes: true}); err != nil {
		t.Fatal(err)
	}
	if index(f.events, "restore") < 0 {
		t.Errorf("the rerun did not place the data: %v", f.events)
	}
	if f.containers["falconpulsar-core"] != imgA {
		t.Errorf("running %v", f.containers)
	}
	if got := f.read(composeFile); got != "old compose" {
		t.Errorf("compose.yml = %q", got)
	}
	if _, err := os.Stat(guardPath(f.home)); !errors.Is(err, os.ErrNotExist) {
		t.Error("guard left behind")
	}
}

func TestPreflightRefusesBeforeTouchingAnything(t *testing.T) {
	cases := map[string]func(f *fake, w *world, p *Point){
		"kept image gone": func(f *fake, _ *world, p *Point) { delete(f.images, p.Services[0].KeepTag) },
		"kept tag moved":  func(f *fake, _ *world, p *Point) { f.images[p.Services[0].KeepTag] = imgB },
		"stack file gone": func(_ *fake, _ *world, p *Point) {
			_ = os.Remove(filepath.Join(p.dir, stackDir, composeFile))
		},
		"stack file changed": func(_ *fake, _ *world, p *Point) {
			_ = os.WriteFile(filepath.Join(p.dir, stackDir, envFile), []byte("tampered"), 0o600)
		},
		"archive damaged": func(_ *fake, w *world, _ *Point) {
			w.inspect = func(string) (databackup.ArchiveInfo, error) {
				return databackup.ArchiveInfo{}, errors.New("unexpected EOF")
			}
		},
		"no room for the data": func(_ *fake, w *world, _ *Point) {
			w.free = func(string) (int64, error) { return 0, nil }
		},
	}
	for name, breakIt := range cases {
		t.Run(name, func(t *testing.T) {
			f, w, p := capturedAndUpdated(t)
			breakIt(f, &w, p)
			err := w.returnTo(context.Background(), ReturnOptions{Yes: true})
			if err == nil {
				t.Fatal("no refusal")
			}
			if !strings.Contains(err.Error(), "nothing was changed") {
				t.Errorf("err = %v", err)
			}
			if f.containers["falconpulsar-core"] != imgB {
				t.Errorf("the running stack was touched: %v", f.containers)
			}
			if len(f.events) != 0 {
				t.Errorf("acted: %v", f.events)
			}
			if got := f.read(composeFile); got != "new compose" {
				t.Errorf("compose.yml = %q", got)
			}
		})
	}
}

func TestNoArchiveNeedsAnExplicitChoice(t *testing.T) {
	f, w := newFake(t)
	p, err := w.capture(context.Background(), ApplyOptions{}, "")
	if err != nil {
		t.Fatal(err)
	}
	f.update()
	if err := w.settle(context.Background(), p, nil); err != nil {
		t.Fatal(err)
	}
	f.events = nil
	err = w.returnTo(context.Background(), ReturnOptions{Yes: true})
	if err == nil || !strings.Contains(err.Error(), "--software-only") || !strings.Contains(err.Error(), "--data") {
		t.Fatalf("err = %v", err)
	}
	if len(f.events) != 0 {
		t.Fatalf("acted: %v", f.events)
	}

	// Software only: the data, and the secrets it was written with, stay. A
	// file the newer software copied into its database gets its name back, or
	// the older software would start without its record.
	env := w.loadEnv(w.home)
	env.GatewayDir = filepath.Join(w.home, "ai-gateway-data")
	w.loadEnv = func(string) databackup.Env { return env }
	if err := os.MkdirAll(env.GatewayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(env.GatewayDir, "conversations.db")
	if err := os.WriteFile(record+".migrated-20991231T000000Z", []byte("record"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := w.returnTo(context.Background(), ReturnOptions{Yes: true, SoftwareOnly: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(record); err != nil {
		t.Errorf("the older software does not find its record: %v", err)
	}
	if index(f.events, "restore") >= 0 {
		t.Errorf("software-only placed data: %v", f.events)
	}
	if f.containers["falconpulsar-core"] != imgA {
		t.Errorf("running %v", f.containers)
	}
	if got := f.read(composeFile); got != "old compose" {
		t.Errorf("compose.yml = %q", got)
	}
	if got := f.read(envFile); !strings.Contains(got, "FP_SECRET=new") {
		t.Errorf("software-only changed the secrets: %q", got)
	}
}

func TestAutoUpdateModeTurnsManualOrTheUpdateComesBack(t *testing.T) {
	f, w := newFake(t)
	f.write(envFile, "FP_DATA_DIR="+filepath.Join(f.home, "data")+"\nFP_UPDATE_MODE=auto\n")
	p, err := w.capture(context.Background(), ApplyOptions{}, ScopeFull)
	if err != nil {
		t.Fatal(err)
	}
	f.update()
	if err := w.settle(context.Background(), p, nil); err != nil {
		t.Fatal(err)
	}
	var set []string
	w.setEnv = func(k, v string) error { set = append(set, k+"="+v); return nil }
	var out bytes.Buffer
	w.stdout = &out
	if err := w.returnTo(context.Background(), ReturnOptions{Yes: true}); err != nil {
		t.Fatal(err)
	}
	if len(set) != 1 || set[0] != "FP_UPDATE_MODE=manual" {
		t.Errorf("set = %v", set)
	}
	if !strings.Contains(out.String(), "now manual") {
		t.Errorf("not told: %s", out.String())
	}
}

func TestConfirmationIsRequiredUnlessYes(t *testing.T) {
	f, w, _ := capturedAndUpdated(t)
	err := w.returnTo(context.Background(), ReturnOptions{Interactive: false})
	if err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("err = %v", err)
	}
	err = w.returnTo(context.Background(), ReturnOptions{Interactive: true, Stdin: strings.NewReader("no\n")})
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("err = %v", err)
	}
	if len(f.events) != 0 {
		t.Errorf("acted: %v", f.events)
	}
	if err := w.returnTo(context.Background(), ReturnOptions{Interactive: true, Stdin: strings.NewReader("rollback\n")}); err != nil {
		t.Fatal(err)
	}
}

func TestNoPointExplains(t *testing.T) {
	_, w := newFake(t)
	err := w.returnTo(context.Background(), ReturnOptions{Yes: true})
	if err == nil || !strings.Contains(err.Error(), "no rollback point") {
		t.Fatalf("err = %v", err)
	}
}

func TestSplitRef(t *testing.T) {
	for ref, want := range map[string][2]string{
		"falconpulsar/core:latest":                {"falconpulsar/core", "latest"},
		"localhost:5000/falconpulsar/core:v1":     {"localhost:5000/falconpulsar/core", "v1"},
		"localhost:5000/falconpulsar/core":        {"localhost:5000/falconpulsar/core", ""},
		"registry.example.com/a/b:0.1.4-alpha.12": {"registry.example.com/a/b", "0.1.4-alpha.12"},
	} {
		if repo, tag := splitRef(ref); repo != want[0] || tag != want[1] {
			t.Errorf("splitRef(%q) = %q, %q", ref, repo, tag)
		}
	}
}

func TestEnvFileValueLastOneWins(t *testing.T) {
	p := filepath.Join(t.TempDir(), ".env")
	_ = os.WriteFile(p, []byte("# FP_VERSION=commented\nFP_VERSION=1\nFP_VERSION=\"2\"\n"), 0o600)
	if got := envFileValue(p, "FP_VERSION"); got != "2" {
		t.Errorf("got %q", got)
	}
}

// A stack with a database: the fake's daemon and files, with the service, its
// image and its container added before the point is taken.
func capturedAndUpdatedWithDB(t *testing.T) (*fake, world, *Point) {
	t.Helper()
	f, w := newFake(t)
	f.withDB = true
	f.images["reg/postgres:latest"] = imgA + "p"
	f.containers["falconpulsar-postgres"] = imgA + "p"
	p, err := w.capture(context.Background(), ApplyOptions{}, ScopeFull)
	if err != nil {
		t.Fatal(err)
	}
	f.update()
	f.images["reg/postgres:latest"] = imgB + "p"
	f.containers["falconpulsar-postgres"] = imgB + "p"
	if err := w.settle(context.Background(), p, nil); err != nil {
		t.Fatal(err)
	}
	f.events = nil
	return f, w, p
}

func TestRollbackLoadsTheDatabaseThroughTheKeptServerAlone(t *testing.T) {
	f, w, p := capturedAndUpdatedWithDB(t)
	saw := false
	f.onRestoreDB = func() {
		saw = true
		// The kept database server, and nothing else, runs while its dump goes in.
		if len(f.containers) != 1 || f.containers["falconpulsar-postgres"] != imgA+"p" {
			t.Errorf("containers while the database is placed: %v", f.containers)
		}
		if f.composeExists() {
			t.Error("compose.yml is on its path while the database is placed")
		}
		if _, err := os.Stat(guardPath(f.home)); err != nil {
			t.Errorf("no guard while the database is placed: %v", err)
		}
	}
	if err := w.returnTo(context.Background(), ReturnOptions{Yes: true}); err != nil {
		t.Fatal(err)
	}
	if !saw {
		t.Fatalf("the database was not placed: %v", f.events)
	}
	files, db, up := index(f.events, "restore"), index(f.events, "restore database"), index(f.events, "compose up -d")
	if files < 0 || db < files || up < db {
		t.Fatalf("order is not files, database, start: %v", f.events)
	}
	alone := "compose -f " + filepath.Join(p.dir, stackDir, composeFile) + " --project-directory " + f.home + " up -d --no-deps postgres"
	if at := index(f.events, alone); at < files || at > db {
		t.Fatalf("the database was not started alone between the files and its dump: %v", f.events)
	}
	if f.containers["falconpulsar-postgres"] != imgA+"p" || f.containers["falconpulsar-core"] != imgA {
		t.Errorf("running %v", f.containers)
	}
}

func TestRollbackStopsWhenTheDatabaseCannotBePlaced(t *testing.T) {
	for name, breakIt := range map[string]func(*fake){
		"not healthy":     func(f *fake) { f.dbUnhealthy = true },
		"dump not loaded": func(f *fake) { f.restoreDBErr = errors.New("pg_restore failed") },
	} {
		t.Run(name, func(t *testing.T) {
			f, w, _ := capturedAndUpdatedWithDB(t)
			breakIt(f)
			err := w.returnTo(context.Background(), ReturnOptions{Yes: true})
			if err == nil || !strings.Contains(err.Error(), "placing the database") {
				t.Fatalf("err = %v", err)
			}
			// Nothing but the database may be running, and nothing can start.
			if f.composeExists() {
				t.Error("compose.yml is back on its path after a failed database step")
			}
			if _, ok := f.containers["falconpulsar-core"]; ok {
				t.Errorf("a service started: %v", f.containers)
			}
			if _, err := os.Stat(guardPath(f.home)); err != nil {
				t.Errorf("the guard is gone: %v", err)
			}
			if index(f.events, "compose up -d") >= 0 {
				t.Errorf("the stack was started: %v", f.events)
			}
			// A second run, with the fault gone, finishes.
			f.dbUnhealthy, f.restoreDBErr = false, nil
			if err := w.returnTo(context.Background(), ReturnOptions{Yes: true}); err != nil {
				t.Fatalf("second run: %v", err)
			}
			if f.containers["falconpulsar-core"] != imgA || !f.composeExists() {
				t.Errorf("after the second run: %v", f.containers)
			}
		})
	}
}

// An archive from before the stack had a database, or software that runs
// none: no dump is loaded and the rollback goes on.
func TestRollbackWithoutADumpOrADatabaseLoadsNothing(t *testing.T) {
	f, w, _ := capturedAndUpdated(t) // the point has no database
	f.withDB = true                  // the archive and the stack now do
	if err := w.returnTo(context.Background(), ReturnOptions{Yes: true}); err != nil {
		t.Fatal(err)
	}
	if index(f.events, "restore database") >= 0 {
		t.Errorf("a dump was loaded for software that runs no database: %v", f.events)
	}
}

// The installer's Upgrade in place takes the point and records the outcome in
// two separate runs of fp.
func TestTakeThenSettleAcrossTwoRuns(t *testing.T) {
	f, w := newFake(t)
	if err := w.take(context.Background(), ApplyOptions{}, true); err != nil {
		t.Fatal(err)
	}
	all, _ := w.points()
	if len(all) != 1 || all[0].State != StateArmed || all[0].Data == nil {
		t.Fatalf("after take: %+v", all)
	}
	f.update()
	if err := w.settleArmed(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if all, _ = w.points(); len(all) != 1 || all[0].State != StateApplied {
		t.Fatalf("after settle: %+v", all)
	}
	// A second settle finds nothing armed and says nothing.
	if err := w.settleArmed(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
}

func TestSettleRecordsTheInstallersFailureAndKeepsThePoint(t *testing.T) {
	f, w := newFake(t)
	if err := w.take(context.Background(), ApplyOptions{}, true); err != nil {
		t.Fatal(err)
	}
	f.update()
	if err := w.settleArmed(context.Background(), "the AI Gateway did not report healthy"); err != nil {
		t.Fatalf("the installer's own failure came back as an error: %v", err)
	}
	all, _ := w.points()
	if len(all) != 1 || all[0].State != StateUpdateFailed || all[0].UpdateError != "the AI Gateway did not report healthy" {
		t.Fatalf("after a failed upgrade: %+v", all)
	}
	// It is the way back.
	if err := w.returnTo(context.Background(), ReturnOptions{Yes: true}); err != nil {
		t.Fatal(err)
	}
	if f.containers["falconpulsar-core"] != imgA {
		t.Errorf("running %v", f.containers)
	}
}

func TestTakeWithoutTheDataOnlyWhenAskedTo(t *testing.T) {
	f, w := newFake(t)
	w.backup = func(context.Context, databackup.Env, string, databackup.BackupOptions) (databackup.Manifest, error) {
		return databackup.Manifest{}, errors.New("no backup key")
	}
	if err := w.take(context.Background(), ApplyOptions{}, false); err == nil {
		t.Fatal("a failed backup took a point without being asked to")
	}
	if all, _ := w.points(); len(all) != 0 {
		t.Fatalf("%d point(s) left behind", len(all))
	}
	var said bytes.Buffer
	w.stderr = &said
	if err := w.take(context.Background(), ApplyOptions{}, true); err != nil {
		t.Fatal(err)
	}
	all, _ := w.points()
	if len(all) != 1 || all[0].State != StateArmed || all[0].Data != nil || all[0].NoDataWhy == "" {
		t.Fatalf("best effort: %+v", all)
	}
	if !strings.Contains(said.String(), "no backup key") || !strings.Contains(said.String(), "not the data") {
		t.Errorf("it did not say why, or what is lost: %q", said.String())
	}
	_ = f
}

func TestSettleWithNothingTakenIsQuiet(t *testing.T) {
	_, w := newFake(t)
	if err := w.settleArmed(context.Background(), "anything"); err != nil {
		t.Fatal(err)
	}
}

// ── A configuration-only point ──────────────────────────────────────────

func TestAConfigPointAsksForCoresConfigurationAndNeverAStop(t *testing.T) {
	_, w := newFake(t)
	var got databackup.BackupOptions
	w.backup = func(_ context.Context, _ databackup.Env, out string, o databackup.BackupOptions) (databackup.Manifest, error) {
		got = o
		return databackup.Manifest{Services: []string{"gateway", "config"}, CreatedAt: "then"}, os.WriteFile(out, []byte("archive"), 0o600)
	}
	p, err := w.capture(context.Background(), ApplyOptions{StopCore: true, ConfirmStop: func(string) bool { return true }}, ScopeConfig)
	if err != nil {
		t.Fatal(err)
	}
	if !got.CoreConfigOnly || got.StopCore || got.ConfirmStop != nil {
		t.Errorf("backup options = %+v: Core's history must stay out and Core must never be stopped", got)
	}
	if p.Data == nil || !p.Data.ConfigOnly() {
		t.Fatalf("data = %+v, want a configuration-only archive", p.Data)
	}
	reread, err := loadPoint(p.Dir())
	if err != nil || !reread.Data.ConfigOnly() {
		t.Errorf("the scope did not survive the point file: %+v, %v", reread, err)
	}
}

// A rollback puts back nothing of Core's, so a point without the copy of its
// catalog is still a whole point, and the update goes on.
func TestAConfigPointWithoutCoresCatalogIsStillTaken(t *testing.T) {
	_, w := newFake(t)
	var said strings.Builder
	w.stderr = &said
	w.backup = func(_ context.Context, _ databackup.Env, out string, _ databackup.BackupOptions) (databackup.Manifest, error) {
		_ = os.WriteFile(out, []byte("archive"), 0o600)
		return databackup.Manifest{Services: []string{"gateway", "config"}}, &databackup.CoreNotCapturedError{Reason: "no backup key"}
	}
	p, err := w.capture(context.Background(), ApplyOptions{}, ScopeConfig)
	if err != nil {
		t.Fatalf("the update was stopped: %v", err)
	}
	if p.Data == nil {
		t.Fatal("the archive was dropped")
	}
	if _, err := os.Stat(p.Data.Archive); err != nil {
		t.Errorf("the archive is gone: %v", err)
	}
	if !strings.Contains(said.String(), "no backup key") {
		t.Errorf("the operator was not told: %q", said.String())
	}
}

func TestAPointFromBeforeTheChoiceIsAFullOne(t *testing.T) {
	if (&Data{}).ConfigOnly() || (*Data)(nil).ConfigOnly() {
		t.Error("a point with no scope must read as full")
	}
	if scopeOf("images") != "" || scopeOf("off") != "" || scopeOf(ScopeConfig) != ScopeConfig || scopeOf(ScopeFull) != ScopeFull {
		t.Error("scopeOf")
	}
}

func TestRollbackToAConfigPointLeavesCoreAlone(t *testing.T) {
	f, w := newFake(t)
	w.backup = func(_ context.Context, _ databackup.Env, out string, _ databackup.BackupOptions) (databackup.Manifest, error) {
		return databackup.Manifest{Services: []string{"gateway", "config"}}, os.WriteFile(out, []byte("archive"), 0o600)
	}
	w.inspect = func(string) (databackup.ArchiveInfo, error) {
		return databackup.ArchiveInfo{
			Manifest: databackup.Manifest{
				Services: []string{"gateway", "config"}, CreatedAt: "then",
				Core: &databackup.CoreCapture{Mode: databackup.CoreConfig},
			},
			ServiceBytes: map[string]int64{"gateway": 1, "core-config": 1},
		}, nil
	}
	var only []string
	w.restore = func(_ context.Context, _ databackup.Env, _ string, o databackup.RestoreOptions) ([]string, error) {
		only = o.Only
		return nil, nil
	}
	w.markCore = func(databackup.Env) (string, error) {
		t.Error("Core was marked for a check of restored data: nothing of Core's is restored")
		return "", nil
	}
	var said strings.Builder
	w.stdout = &said
	if _, err := w.capture(context.Background(), ApplyOptions{}, ScopeConfig); err != nil {
		t.Fatal(err)
	}
	f.update()
	if err := w.returnTo(context.Background(), ReturnOptions{Yes: true}); err != nil {
		t.Fatal(err)
	}
	for _, s := range only {
		if s == "core" {
			t.Errorf("the restore was asked for core: %v", only)
		}
	}
	for _, want := range []string{"Core's data directory is not touched", "Core's data directory was left as it is"} {
		if !strings.Contains(said.String(), want) {
			t.Errorf("the operator was not told %q:\n%s", want, said.String())
		}
	}
}

func TestSettleSaysWhenAFailedUpdateChangedNoService(t *testing.T) {
	f, w := newFake(t)
	p, err := w.capture(context.Background(), ApplyOptions{}, ScopeFull)
	if err != nil {
		t.Fatal(err)
	}
	var errOut bytes.Buffer
	w.stderr = &errOut
	// fp wrote a setting to .env, then the download was refused.
	f.write(envFile, "FP_DATA_DIR="+filepath.Join(f.home, "data")+"\nFP_SECRET=old\nFP_BACKUP_KEY=x\n")
	if err := w.settle(context.Background(), p, errors.New("the images could not be downloaded: 429 Too Many Requests")); err == nil {
		t.Fatal("a failed update settled as a success")
	}
	got := errOut.String()
	if !strings.Contains(got, "failed before any service changed") || strings.Contains(got, "way back is ready") {
		t.Errorf("got:\n%s", got)
	}

	// Once a service's image changed, the way back is what to say.
	errOut.Reset()
	f.update()
	_ = w.settle(context.Background(), p, errors.New("up failed"))
	if !strings.Contains(errOut.String(), "Its way back is ready") {
		t.Errorf("got:\n%s", errOut.String())
	}
}
