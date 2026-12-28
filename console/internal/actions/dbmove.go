// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package actions

// What `fp update --apply` does around the move of the services' records
// from SQLite files into the database.
//
// A service makes the copy itself on its first start with an image that
// keeps its record in the database. The update that brings that image:
//
//  1. takes a backup first, and stops with nothing changed if it cannot;
//  2. stops when the database already holds a copy and the files are here
//     too (a second attempt), and names the files;
//  3. puts the files back under their own names if it fails afterwards.
//
// The installer's own upgrade does 1 and 2 the same (shared/lib/existing.sh):
// same order, same switches, same words. It copies the files itself where fp
// cannot, and it does not do 3: its next run goes on with the database.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/falconpulsar/falconpulsar-installer/console/internal/databackup"
)

// moveServices ties each service that has files to copy to its name in
// compose.yml, its image and its container.
var moveServices = []struct{ service, composeName, imageBaseName, container string }{
	{"gateway", "ai-gateway", "ai-gateway", "falconpulsar-ai-gateway"},
	{"engine", "ai-engine", "ai-engine", "falconpulsar-ai-engine"},
	{"copilot", "copilot", "copilot", "falconpulsar-copilot"},
}

// Stand-ins for Docker, so tests run without it.
var (
	composeRun = Compose

	// composeImages returns the image each service of this stack runs, as
	// compose resolves it (overrides and tag settings included).
	composeImages = func(ctx context.Context) map[string]string {
		args := append(append([]string{"compose"}, composeProfileArgs()...), "config", "--format", "json")
		cmd := dockerCmd(ctx, args...)
		cmd.Dir = HomeDir()
		out, err := cmd.Output()
		if err != nil {
			return nil
		}
		var cfg struct {
			Services map[string]struct {
				Image string `json:"image"`
			} `json:"services"`
		}
		if json.Unmarshal(out, &cfg) != nil {
			return nil
		}
		images := map[string]string{}
		for name, s := range cfg.Services {
			images[name] = s.Image
		}
		return images
	}

	// localImageRequires returns the requirement names of an image already
	// on this machine; nothing when it is not here.
	localImageRequires = func(ctx context.Context, ref string) []string {
		out, err := dockerCmd(ctx, "image", "inspect", ref,
			"--format", `{{index .Config.Labels "`+requiresLabel+`"}}`).Output()
		if err != nil {
			return nil
		}
		var names []string
		for _, name := range strings.Split(string(out), ",") {
			if name = strings.ToLower(strings.TrimSpace(name)); name != "" {
				names = append(names, name)
			}
		}
		return names
	}

	moveBackup = func(ctx context.Context, e databackup.Env, out string, log io.Writer) error {
		_, err := databackup.Backup(ctx, e, out, databackup.BackupOptions{SkipCore: true, Log: log})
		return err
	}

	readDatabaseCopies = databackup.ReadDatabaseCopies

	useFilesAgain = databackup.UseFilesAgain

	databaseRunning = func(ctx context.Context) bool { return containerRunning(ctx, "falconpulsar-postgres") }

	waitDatabaseHealthy = func(ctx context.Context) bool {
		return databackup.WaitPostgresHealthy(ctx, 2*time.Minute)
	}

	// waitContainerHealthy waits until a container's own health check
	// passes. A container without one counts as healthy once it runs.
	waitContainerHealthy = func(ctx context.Context, name string, timeout time.Duration) bool {
		deadline := time.Now().Add(timeout)
		for {
			out, err := dockerCmd(ctx, "inspect", "-f",
				"{{.State.Status}}|{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}", name).Output()
			if err == nil {
				status, health, _ := strings.Cut(strings.TrimSpace(string(out)), "|")
				if status == "running" && (health == "healthy" || health == "none") {
					return true
				}
			}
			if time.Now().After(deadline) || ctx.Err() != nil {
				return false
			}
			select {
			case <-ctx.Done():
				return false
			case <-time.After(2 * time.Second):
			}
		}
	}

	moveNow = func() time.Time { return time.Now().UTC() }
)

// databaseMove is one update's view of the move.
type databaseMove struct {
	env databackup.Env
	// stores are the files the services will copy when they start: there
	// under their own names, and their service's new image keeps its record
	// in the database. Empty on every other update.
	stores []databackup.LegacyStore
	backup string // the archive made before the move, if one was made
	since  string // set when the services are about to start; "" before
}

func requiresDatabase(names []string) bool {
	for _, n := range names {
		if n == "postgres" {
			return true
		}
	}
	return false
}

// pendingDatabaseMove finds the files this update would have the services
// copy. Looked at before anything is pulled: the image a service is about to
// get is read from the registry, and from this machine for an image that is
// already here (a pull that changes nothing, a site that loads its images
// from a file).
func pendingDatabaseMove(ctx context.Context) *databaseMove {
	m := &databaseMove{env: databackup.LoadEnv(HomeDir())}
	present := databackup.PresentLegacyStores(m.env)
	if len(present) == 0 {
		return m
	}
	registry := envFromDotEnv("FP_REGISTRY")
	if registry == "" {
		registry = "falconpulsar"
	}
	tag := envFromDotEnv("FP_VERSION")
	if tag == "" {
		tag = "latest"
	}
	images := composeImages(ctx)
	moving := map[string]bool{}
	for _, svc := range moveServices {
		has := false
		for _, s := range present {
			has = has || s.Service == svc.service
		}
		if !has {
			continue
		}
		ref := images[svc.composeName]
		if ref == "" {
			ref = componentImageRef(registry, tag, svc.imageBaseName)
		}
		moving[svc.service] = requiresDatabase(remoteRequirements(ctx, ref)) ||
			requiresDatabase(localImageRequires(ctx, ref))
	}
	for _, s := range present {
		if moving[s.Service] {
			m.stores = append(m.stores, s)
		}
	}
	return m
}

func (m *databaseMove) pending() bool { return len(m.stores) > 0 }

// backupFirst writes one archive of the services' records and the stack's
// settings while the stack still runs the version it has. Core's data is
// left out: this update does not touch it. An error means the update must
// stop; nothing has been changed yet.
func (m *databaseMove) backupFirst(ctx context.Context, stdout, stderr io.Writer) error {
	if !m.pending() {
		return nil
	}
	if os.Getenv("FP_SKIP_DATABASE_MOVE_BACKUP") == "1" {
		fmt.Fprintln(stdout, "FP_SKIP_DATABASE_MOVE_BACKUP=1: no backup is made before the services' records move into the database.")
		return nil
	}
	fmt.Fprintln(stdout, "Backing up the services' records before they move into the database…")
	fp := filepath.Join(HomeDir(), "bin", "fp")
	dir := filepath.Join(HomeDir(), "backups")
	stopped := func(cause error) error {
		fmt.Fprintf(stderr, "The backup before the move into the database failed: %v\n", cause)
		fmt.Fprintln(stderr, "Update stopped. Nothing was changed.")
		fmt.Fprintf(stderr, "The services must be running for it: check with %s status, then run the update again.\n", fp)
		fmt.Fprintf(stderr, "If you already hold a copy of %s, run the update again with FP_SKIP_DATABASE_MOVE_BACKUP=1.\n", HomeDir())
		return errors.New("the backup before the move into the database failed")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return stopped(err)
	}
	// Run as root on a stack another user owns, a link in place of this
	// folder would have the archive written, and its owner changed,
	// somewhere else. Only a real folder is used.
	if st, err := os.Lstat(dir); err != nil || !st.IsDir() {
		return stopped(fmt.Errorf("%s is not a folder", dir))
	}
	out := filepath.Join(dir, "before-database-"+moveNow().Format(databackup.MoveStampLayout)+".tar.gz")
	if err := moveBackup(ctx, m.env, out, stderr); err != nil {
		_ = os.Remove(out)
		return stopped(err)
	}
	if st, err := os.Stat(out); err != nil || st.Size() == 0 {
		_ = os.Remove(out)
		return stopped(errors.New("no archive was written"))
	}
	// The archive holds .env: readable by the stack's owner only.
	_ = os.Chmod(out, 0o600)
	if o := m.env.Owner; o != nil && os.Geteuid() == 0 {
		_ = os.Lchown(dir, o.UID, o.GID)
		_ = os.Lchown(out, o.UID, o.GID)
	}
	m.backup = out
	fmt.Fprintf(stdout, "Backup written: %s\n", out)
	return nil
}

// checkSecondAttempt stops the update when a file is here under its own name
// AND the database already holds that service's record, from an update that
// failed or was undone. The service would use the record in the database and
// leave the file alone, so whatever was done with the previous version since
// then would stay behind without a word. FP_DATABASE_MOVE=use-database goes
// on with the record in the database; use-files sets that record aside so the
// files are copied again. Runs before a service is changed; the database alone is started if it
// is not running, to be asked.
func (m *databaseMove) checkSecondAttempt(ctx context.Context, stdout, stderr io.Writer) error {
	if !m.pending() {
		return nil
	}
	if !databaseRunning(ctx) {
		if err := composeRun(ctx, io.Discard, io.Discard, "up", "-d", "postgres"); err != nil || !waitDatabaseHealthy(ctx) {
			fmt.Fprintln(stderr, "The database did not start, so the update cannot tell whether it already holds the services' records. No service was changed.")
			return errors.New("the database did not start")
		}
	}
	copies, err := readDatabaseCopies(ctx, m.env)
	if err != nil {
		fmt.Fprintln(stderr, "The database could not be asked whether it already holds the services' records. No service was changed.")
		return errors.New("the database could not be asked")
	}
	found := copies.AlreadyCopied(m.stores)
	if len(found) == 0 {
		return nil
	}
	switch os.Getenv("FP_DATABASE_MOVE") {
	case "use-database":
		fmt.Fprintln(stdout, "FP_DATABASE_MOVE=use-database: the record in the database is used. These files stay where they are and are not read:")
		for _, s := range found {
			fmt.Fprintf(stdout, "  %s\n", s.Path)
		}
		return nil
	case "use-files":
		// The services that own these records are stopped first: a record is
		// never renamed under a service that may be writing to it.
		services := databackup.ComposeServicesOf(found)
		if err := composeRun(ctx, io.Discard, stderr, append([]string{"stop"}, services...)...); err != nil {
			fmt.Fprintf(stderr, "%s could not be stopped, so the copy in the database was left as it is.\n", strings.Join(services, ", "))
			return errors.New("the services could not be stopped")
		}
		asides, err := useFilesAgain(ctx, m.env, found, copies)
		if err != nil {
			fmt.Fprintf(stderr, "The copy in the database could not be set aside: %v\n", err)
			if len(asides) > 0 {
				fmt.Fprintf(stderr, "Set aside before that, and still in the database: %s\n", strings.Join(asides, ", "))
			}
			fmt.Fprintf(stderr, "%s stopped and were not started again. No file was changed.\n", strings.Join(services, ", "))
			return errors.New("the copy in the database could not be set aside")
		}
		fmt.Fprintln(stdout, "FP_DATABASE_MOVE=use-files: the files are copied into the database again. These are read:")
		for _, s := range found {
			fmt.Fprintf(stdout, "  %s\n", s.Path)
		}
		if len(asides) > 0 {
			fmt.Fprintf(stdout, "The copy the database held was set aside, not dropped: %s. fp cleanup lists it.\n", strings.Join(asides, ", "))
		}
		return nil
	}
	fmt.Fprintln(stderr, "The database already holds a copy of these records, from an earlier update, and the files are here too:")
	for _, s := range found {
		fmt.Fprintf(stderr, "  %s\n", s.Path)
	}
	fmt.Fprintln(stderr, "The services would use the copy in the database and leave these files alone: anything done with the previous version since that update would stay behind.")
	fmt.Fprintln(stderr, "No service was changed. Run the update again with one of:")
	fmt.Fprintln(stderr, "  FP_DATABASE_MOVE=use-database   go on with the copy in the database; the files stay and are not read")
	fmt.Fprintln(stderr, "  FP_DATABASE_MOVE=use-files      copy the files in again; the copy in the database is set aside, not dropped")
	return errors.New("the database already holds a copy of the services' records")
}

// servicesStarting marks the moment the services are started with the
// database for the first time: a file renamed from here on is this update's.
func (m *databaseMove) servicesStarting() {
	if m.pending() {
		m.since = moveNow().Format(databackup.MoveStampLayout)
	}
}

// waitServices waits for every service that had a file to copy. A copy that
// fails stops that service's start, so its container never turns healthy.
// Returns the first container that did not.
func (m *databaseMove) waitServices(ctx context.Context) string {
	if m.since == "" {
		return ""
	}
	for _, svc := range moveServices {
		if svc.service == "gateway" {
			continue // the update waits for the Gateway on every run
		}
		moving := false
		for _, s := range m.stores {
			moving = moving || s.Service == svc.service
		}
		if moving && !waitContainerHealthy(ctx, svc.container, 180*time.Second) {
			return svc.container
		}
	}
	return ""
}

// failed is called when the update fails after servicesStarting. It puts the
// files back as the previous version reads them, and names the backup.
func (m *databaseMove) failed(stderr io.Writer) {
	if m.since == "" {
		return
	}
	count := databackup.RestoreLegacyStoreFiles(m.env, m.since)
	m.since = ""
	if count > 0 {
		fmt.Fprintln(stderr, "The update failed after the services' records were copied into the database.")
		fmt.Fprintf(stderr, "%d file(s) are back under their own names, as the previous version reads them.\n", count)
		fmt.Fprintln(stderr, "The copy in the database is kept. A service that finds its record there uses it and leaves its file alone.")
	}
	if m.backup != "" {
		fmt.Fprintf(stderr, "The backup made before the move: %s (restore with: fp restore <file>)\n", m.backup)
	}
}
