// SPDX-License-Identifier: AGPL-3.0-only
package actions

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/falconpulsar/falconpulsar-installer/console/internal/databackup"
)

// moveStack is a stack whose services still keep their records in files,
// with every call to Docker replaced. It records, in order, what the update
// did.
type moveStack struct {
	home, gw, eng, cop string
	steps              []string
	copies             databackup.DatabaseCopies
	copiesErr          error
	useFilesErr        error
	usedFiles          []databackup.LegacyStore
	backupErr          error
	upErr              error
	gatewayOK          bool
	unhealthy          string // a container that never turns healthy
	dbRunning          bool
	// rename stands for the services' first start: each file is copied and
	// renamed, as a service does.
	rename bool
}

func newMoveStack(t *testing.T) *moveStack {
	t.Helper()
	home := t.TempDir()
	s := &moveStack{home: home, gw: filepath.Join(home, "ai-gateway-data"), eng: filepath.Join(home, "ai-engine-data"),
		cop: filepath.Join(home, "copilot-data"), gatewayOK: true, dbRunning: true, rename: true,
		copies: databackup.DatabaseCopies{GatewayFiles: map[string]bool{}}}
	t.Setenv("FP_HOME", home)
	t.Setenv("FP_SKIP_DATABASE_MOVE_BACKUP", "")
	t.Setenv("FP_DATABASE_MOVE", "")
	env := "FP_DATA_DIR=" + filepath.Join(home, "data") + "\nFP_AI_ENGINE_ENABLED=true\nFP_COPILOT_ENABLED=true\n" +
		"FP_MCP_ENABLED=false\nFP_GATEWAY_SECRET=x\nFP_API_KEY=k\n"
	if err := os.WriteFile(filepath.Join(home, ".env"), []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{
		filepath.Join(s.gw, "conversations.db"), filepath.Join(s.gw, "conversations.db-journal"),
		filepath.Join(s.gw, "ssr.db"), filepath.Join(s.eng, "db", "fp-agentics.db"),
		filepath.Join(s.cop, "command-center.db"),
	} {
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("SQLite format 3\x00"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	keep := []any{composeRun, composeImages, localImageRequires, moveBackup, readDatabaseCopies,
		databaseRunning, waitDatabaseHealthy, waitContainerHealthy, moveNow, gatewayHealthy, inspectRemoteImage}
	keptUseFiles := useFilesAgain
	useFilesAgain = func(_ context.Context, _ databackup.Env, found []databackup.LegacyStore, _ databackup.DatabaseCopies) ([]string, error) {
		s.steps = append(s.steps, "set the database's copy aside")
		s.usedFiles = found
		if s.useFilesErr != nil {
			return nil, s.useFilesErr
		}
		return []string{"engine_pre_restore_20261205_100000"}, nil
	}
	t.Cleanup(func() {
		useFilesAgain = keptUseFiles
		composeRun = keep[0].(func(context.Context, io.Writer, io.Writer, ...string) error)
		composeImages = keep[1].(func(context.Context) map[string]string)
		localImageRequires = keep[2].(func(context.Context, string) []string)
		moveBackup = keep[3].(func(context.Context, databackup.Env, string, io.Writer) error)
		readDatabaseCopies = keep[4].(func(context.Context, databackup.Env) (databackup.DatabaseCopies, error))
		databaseRunning = keep[5].(func(context.Context) bool)
		waitDatabaseHealthy = keep[6].(func(context.Context) bool)
		waitContainerHealthy = keep[7].(func(context.Context, string, time.Duration) bool)
		moveNow = keep[8].(func() time.Time)
		gatewayHealthy = keep[9].(func(context.Context, int) bool)
		inspectRemoteImage = keep[10].(func(context.Context, string) ([]byte, error))
	})

	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	moveNow = func() time.Time { now = now.Add(time.Second); return now }
	// The registry: every service's new image keeps its record in the database.
	inspectRemoteImage = func(_ context.Context, ref string) ([]byte, error) {
		return []byte(`{"config":{"Labels":{"com.falconpulsar.requires":"postgres"}}}`), nil
	}
	composeImages = func(context.Context) map[string]string { return nil }
	localImageRequires = func(context.Context, string) []string { return nil }
	composeRun = func(_ context.Context, _, _ io.Writer, args ...string) error {
		step := "compose " + strings.Join(args, " ")
		s.steps = append(s.steps, step)
		if step == "compose up -d" {
			if s.upErr != nil {
				return s.upErr
			}
			if s.rename {
				s.servicesCopy(t)
			}
		}
		return nil
	}
	moveBackup = func(_ context.Context, e databackup.Env, out string, _ io.Writer) error {
		s.steps = append(s.steps, "backup")
		if s.backupErr != nil {
			return s.backupErr
		}
		return os.WriteFile(out, []byte("archive"), 0o644)
	}
	readDatabaseCopies = func(context.Context, databackup.Env) (databackup.DatabaseCopies, error) {
		s.steps = append(s.steps, "ask database")
		return s.copies, s.copiesErr
	}
	databaseRunning = func(context.Context) bool { return s.dbRunning }
	waitDatabaseHealthy = func(context.Context) bool { return true }
	waitContainerHealthy = func(_ context.Context, name string, _ time.Duration) bool { return name != s.unhealthy }
	gatewayHealthy = func(context.Context, int) bool { return s.gatewayOK }
	return s
}

// servicesCopy renames each file the way a service does after copying it.
func (s *moveStack) servicesCopy(t *testing.T) {
	t.Helper()
	stamp := moveNow().Format(databackup.MoveStampLayout)
	for _, f := range []string{
		filepath.Join(s.gw, "conversations.db"), filepath.Join(s.gw, "ssr.db"),
		filepath.Join(s.eng, "db", "fp-agentics.db"), filepath.Join(s.cop, "command-center.db"),
	} {
		if err := os.Rename(f, f+".migrated-"+stamp); err != nil {
			t.Fatal(err)
		}
	}
	j := filepath.Join(s.gw, "conversations.db-journal")
	if err := os.Rename(j, filepath.Join(s.gw, "conversations.db.migrated-"+stamp+"-journal")); err != nil {
		t.Fatal(err)
	}
}

func (s *moveStack) apply() (string, string, error) {
	var out, errOut bytes.Buffer
	err := ApplyUpdates(context.Background(), &out, &errOut)
	return out.String(), errOut.String(), err
}

func (s *moveStack) index(step string) int {
	for i, got := range s.steps {
		if got == step {
			return i
		}
	}
	return -1
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func backups(t *testing.T, home string) []string {
	t.Helper()
	got, _ := filepath.Glob(filepath.Join(home, "backups", "before-database-*.tar.gz"))
	return got
}

func TestUpdateBacksUpBeforeTheMoveAndInOrder(t *testing.T) {
	s := newMoveStack(t)
	out, errOut, err := s.apply()
	if err != nil {
		t.Fatalf("update failed: %v\n%s", err, errOut)
	}
	b := backups(t, s.home)
	if len(b) != 1 {
		t.Fatalf("backups = %v", b)
	}
	if st, _ := os.Stat(b[0]); st.Mode().Perm() != 0o600 {
		t.Errorf("the archive holds .env, yet its mode is %v", st.Mode().Perm())
	}
	if !strings.Contains(out, b[0]) {
		t.Errorf("the archive is not named:\n%s", out)
	}
	// Backup, then pull, then the second-attempt question, then the start.
	order := []string{"backup", "compose pull", "ask database", "compose up -d"}
	last := -1
	for _, step := range order {
		i := s.index(step)
		if i <= last {
			t.Fatalf("%q out of order: %v", step, s.steps)
		}
		last = i
	}
	if !strings.Contains(out, "Update complete.") {
		t.Errorf("out:\n%s", out)
	}
}

func TestUpdateStopsBeforeAnythingWhenTheBackupFails(t *testing.T) {
	s := newMoveStack(t)
	s.backupErr = errors.New("falconpulsar-ai-gateway is not running")
	envBefore, _ := os.ReadFile(filepath.Join(s.home, ".env"))
	_, errOut, err := s.apply()
	if err == nil {
		t.Fatal("the update went ahead without a backup")
	}
	for _, want := range []string{"Nothing was changed", "not running", "FP_SKIP_DATABASE_MOVE_BACKUP=1"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr lacks %q:\n%s", want, errOut)
		}
	}
	if len(s.steps) != 1 || s.steps[0] != "backup" {
		t.Errorf("something ran besides the backup: %v", s.steps)
	}
	if after, _ := os.ReadFile(filepath.Join(s.home, ".env")); !bytes.Equal(envBefore, after) {
		t.Errorf(".env was rewritten")
	}
	if len(backups(t, s.home)) != 0 {
		t.Errorf("a failed backup left a file: %v", backups(t, s.home))
	}
}

func TestUpdateMakesNoBackupWhenThereIsNothingToMove(t *testing.T) {
	t.Run("the operator holds a copy", func(t *testing.T) {
		s := newMoveStack(t)
		t.Setenv("FP_SKIP_DATABASE_MOVE_BACKUP", "1")
		out, _, err := s.apply()
		if err != nil || s.index("backup") != -1 || !strings.Contains(out, "FP_SKIP_DATABASE_MOVE_BACKUP=1") {
			t.Fatalf("err=%v steps=%v out=%s", err, s.steps, out)
		}
	})
	t.Run("the new images still keep their records in files", func(t *testing.T) {
		s := newMoveStack(t)
		s.rename = false
		inspectRemoteImage = func(context.Context, string) ([]byte, error) { return []byte(`{"config":{"Labels":{}}}`), nil }
		_, _, err := s.apply()
		if err != nil || s.index("backup") != -1 || s.index("ask database") != -1 {
			t.Fatalf("err=%v steps=%v", err, s.steps)
		}
	})
	t.Run("the files were copied by an earlier update", func(t *testing.T) {
		s := newMoveStack(t)
		s.servicesCopy(t)
		s.rename = false
		_, _, err := s.apply()
		if err != nil || s.index("backup") != -1 || s.index("ask database") != -1 {
			t.Fatalf("err=%v steps=%v", err, s.steps)
		}
	})
	t.Run("an image already on this machine counts", func(t *testing.T) {
		newMoveStack(t)
		inspectRemoteImage = func(context.Context, string) ([]byte, error) { return nil, errors.New("offline") }
		composeImages = func(context.Context) map[string]string {
			return map[string]string{"ai-gateway": "local/ai-gateway:dev"}
		}
		localImageRequires = func(_ context.Context, ref string) []string {
			if ref == "local/ai-gateway:dev" {
				return []string{"postgres"}
			}
			return nil
		}
		m := pendingDatabaseMove(context.Background())
		if len(m.stores) != 2 {
			t.Fatalf("only the Gateway's two files move, got %+v", m.stores)
		}
	})
}

func TestUpdateStopsOnASecondAttempt(t *testing.T) {
	s := newMoveStack(t)
	s.copies = databackup.DatabaseCopies{EngineTables: 3, GatewayFiles: map[string]bool{"conversations.db": true}}
	_, errOut, err := s.apply()
	if err == nil {
		t.Fatal("the update went ahead over a copy already in the database")
	}
	for _, want := range []string{filepath.Join(s.gw, "conversations.db"), filepath.Join(s.eng, "db", "fp-agentics.db"),
		"No service was changed", "FP_DATABASE_MOVE=use-database", "FP_DATABASE_MOVE=use-files"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr lacks %q:\n%s", want, errOut)
		}
	}
	// ssr.db is not in the Gateway's list and Command Center's record is empty.
	for _, not := range []string{"ssr.db", "command-center.db"} {
		if strings.Contains(errOut, not) {
			t.Errorf("%s was named, yet the database holds no copy of it:\n%s", not, errOut)
		}
	}
	if s.index("compose up -d") != -1 {
		t.Errorf("the services were started: %v", s.steps)
	}
	if !exists(filepath.Join(s.gw, "conversations.db")) {
		t.Error("a file was touched")
	}

	t.Run("use-database goes on", func(t *testing.T) {
		s := newMoveStack(t)
		s.copies = databackup.DatabaseCopies{CopilotTables: 1, GatewayFiles: map[string]bool{}}
		s.rename = false
		t.Setenv("FP_DATABASE_MOVE", "use-database")
		out, errOut, err := s.apply()
		if err != nil || s.index("compose up -d") == -1 {
			t.Fatalf("err=%v steps=%v\n%s", err, s.steps, errOut)
		}
		if !strings.Contains(out, filepath.Join(s.cop, "command-center.db")) || !strings.Contains(out, "not read") {
			t.Errorf("out:\n%s", out)
		}
	})
	t.Run("use-files stops the owners, sets the copy aside, and goes on", func(t *testing.T) {
		s := newMoveStack(t)
		s.copies = databackup.DatabaseCopies{EngineTables: 3, GatewayFiles: map[string]bool{"conversations.db": true}}
		t.Setenv("FP_DATABASE_MOVE", "use-files")
		out, errOut, err := s.apply()
		if err != nil {
			t.Fatalf("err=%v steps=%v\n%s", err, s.steps, errOut)
		}
		stop, aside, up := s.index("compose stop ai-gateway ai-engine"), s.index("set the database's copy aside"), s.index("compose up -d")
		if stop == -1 || !(stop < aside && aside < up) {
			t.Fatalf("order: stop=%d aside=%d up=%d in %v", stop, aside, up, s.steps)
		}
		if len(s.usedFiles) != 2 {
			t.Errorf("files handed over: %+v", s.usedFiles)
		}
		for _, want := range []string{"These are read", filepath.Join(s.eng, "db", "fp-agentics.db"),
			"set aside, not dropped: engine_pre_restore_20261205_100000", "fp cleanup"} {
			if !strings.Contains(out, want) {
				t.Errorf("out lacks %q:\n%s", want, out)
			}
		}
	})
	t.Run("use-files that cannot set the copy aside starts nothing", func(t *testing.T) {
		s := newMoveStack(t)
		s.copies = databackup.DatabaseCopies{CopilotTables: 2, GatewayFiles: map[string]bool{}}
		s.useFilesErr = errors.New("permission denied")
		t.Setenv("FP_DATABASE_MOVE", "use-files")
		_, errOut, err := s.apply()
		if err == nil || s.index("compose up -d") != -1 {
			t.Fatalf("err=%v steps=%v", err, s.steps)
		}
		if !strings.Contains(errOut, "permission denied") || !strings.Contains(errOut, "copilot stopped and were not started again") {
			t.Errorf("stderr:\n%s", errOut)
		}
		if !exists(filepath.Join(s.cop, "command-center.db")) {
			t.Error("a file was touched")
		}
	})
	t.Run("a database that cannot be asked stops the update", func(t *testing.T) {
		s := newMoveStack(t)
		s.copiesErr = errors.New("connection refused")
		_, errOut, err := s.apply()
		if err == nil || s.index("compose up -d") != -1 || !strings.Contains(errOut, "No service was changed") {
			t.Fatalf("err=%v steps=%v\n%s", err, s.steps, errOut)
		}
	})
	t.Run("a stopped database is started alone, then asked", func(t *testing.T) {
		s := newMoveStack(t)
		s.dbRunning = false
		if _, errOut, err := s.apply(); err != nil {
			t.Fatalf("%v\n%s", err, errOut)
		}
		if i, j := s.index("compose up -d postgres"), s.index("ask database"); i == -1 || j < i || s.index("compose up -d") < j {
			t.Errorf("steps: %v", s.steps)
		}
	})
}

func TestUpdatePutsTheFilesBackWhenItFailsAfterTheMove(t *testing.T) {
	check := func(t *testing.T, s *moveStack) {
		t.Helper()
		// A file renamed by an earlier update is not this update's to put back.
		old := filepath.Join(s.gw, "knowledge.db.migrated-20251101T000000Z")
		if err := os.WriteFile(old, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, errOut, err := s.apply()
		if err == nil {
			t.Fatal("the update reported success")
		}
		for _, f := range []string{
			filepath.Join(s.gw, "conversations.db"), filepath.Join(s.gw, "conversations.db-journal"),
			filepath.Join(s.gw, "ssr.db"), filepath.Join(s.eng, "db", "fp-agentics.db"),
			filepath.Join(s.cop, "command-center.db"),
		} {
			if !exists(f) {
				t.Errorf("%s was not put back", f)
			}
		}
		if exists(filepath.Join(s.gw, "knowledge.db")) || !exists(old) {
			t.Error("a file from an earlier update was put back")
		}
		b := backups(t, s.home)
		if len(b) != 1 || !strings.Contains(errOut, b[0]) || !strings.Contains(errOut, "5 file(s) are back") {
			t.Errorf("backups=%v stderr:\n%s", b, errOut)
		}
	}
	t.Run("the Gateway does not turn healthy", func(t *testing.T) {
		s := newMoveStack(t)
		s.gatewayOK = false
		check(t, s)
	})
	t.Run("the Engine does not turn healthy", func(t *testing.T) {
		s := newMoveStack(t)
		s.unhealthy = "falconpulsar-ai-engine"
		check(t, s)
	})
	t.Run("Command Center does not turn healthy", func(t *testing.T) {
		s := newMoveStack(t)
		s.unhealthy = "falconpulsar-copilot"
		check(t, s)
	})
}

// A file that is there under its own name is never replaced.
func TestPutBackNeverReplacesAFile(t *testing.T) {
	s := newMoveStack(t)
	e := databackup.LoadEnv(s.home)
	f := filepath.Join(s.gw, "ssr.db")
	if err := os.WriteFile(f+".migrated-20261205T100000Z", []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n := databackup.RestoreLegacyStoreFiles(e, "20261205T090000Z"); n != 0 {
		t.Fatalf("put back %d", n)
	}
	if got, _ := os.ReadFile(f); string(got) == "old" {
		t.Error("the file in use was replaced")
	}
}

// A link in place of the backups folder is not followed.
func TestUpdateRefusesABackupsFolderThatIsALink(t *testing.T) {
	s := newMoveStack(t)
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(s.home, "backups")); err != nil {
		t.Fatal(err)
	}
	_, errOut, err := s.apply()
	if err == nil || !strings.Contains(errOut, "Nothing was changed") || len(s.steps) != 0 {
		t.Fatalf("err=%v steps=%v\n%s", err, s.steps, errOut)
	}
	if left, _ := os.ReadDir(elsewhere); len(left) != 0 {
		t.Errorf("something was written through the link: %v", left)
	}
}
