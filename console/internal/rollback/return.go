// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package rollback

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/falconpulsar/falconpulsar-installer/console/internal/actions"
	"github.com/falconpulsar/falconpulsar-installer/console/internal/databackup"
)

// Phases of a rollback, in order. Each is written to the guard before it starts,
// so a rollback run again knows what is already done.
const (
	phaseFence = "fence" // removing the containers
	phaseStack = "stack" // compose.yml off its path, the other files and tags back
	phaseData  = "data"  // placing the data
	phaseArm   = "arm"   // compose.yml back
)

var phaseOrder = map[string]int{phaseFence: 0, phaseStack: 1, phaseData: 2, phaseArm: 3}

// journal is the guard file: its existence means a rollback has begun and not
// finished, and actions.Compose refuses to start anything while it exists.
type journal struct {
	Stamp        string    `json:"stamp"`
	Phase        string    `json:"phase"`
	StartedAt    time.Time `json:"started_at"`
	Archive      string    `json:"archive,omitempty"`
	SoftwareOnly bool      `json:"software_only,omitempty"`
	// Displaced holds the images the stack ran when the rollback began; they
	// are removed once the old software is healthy, if nothing else tags them.
	Displaced []string `json:"displaced,omitempty"`
	Aside     string   `json:"aside,omitempty"`
}

func guardPath(home string) string {
	return filepath.Join(home, actions.RollbackDirName, actions.RollbackGuardName)
}

func readGuard(home string) (*journal, error) {
	data, err := os.ReadFile(guardPath(home))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var j journal
	if err := json.Unmarshal(data, &j); err != nil {
		return &journal{Stamp: "(unreadable)"}, err
	}
	return &j, nil
}

func writeGuard(home string, j *journal) error {
	data, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(guardPath(home), data, 0o600)
}

// ReturnOptions are what `fp rollback` passes.
type ReturnOptions struct {
	Stamp string
	// SoftwareOnly returns the images and stack files and leaves the data as
	// the newer software left it.
	SoftwareOnly bool
	// DataFile is an fp backup archive to use instead of the point's own.
	DataFile string
	Yes      bool
	Stdin    io.Reader
	// Interactive says a person can answer the confirmation.
	Interactive bool
	Stdout      io.Writer
	Stderr      io.Writer
}

// Return is `fp rollback`.
func Return(ctx context.Context, o ReturnOptions) error {
	return realWorld(o.Stdout, o.Stderr).returnTo(ctx, o)
}

func (w world) returnTo(ctx context.Context, o ReturnOptions) error {
	j, err := readGuard(w.home)
	if err != nil {
		return fmt.Errorf("%s: %w", guardPath(w.home), err)
	}
	resuming := j != nil
	if resuming {
		if o.Stamp != "" && o.Stamp != j.Stamp {
			return fmt.Errorf("a rollback to point %s did not finish: finish that one first (fp rollback)", j.Stamp)
		}
		o.Stamp = j.Stamp
		o.SoftwareOnly = j.SoftwareOnly
		o.DataFile = j.Archive
	}
	p, err := w.newest(o.Stamp)
	if err != nil {
		return err
	}
	if p == nil {
		return errors.New("there is no rollback point on this machine. fp update --apply takes one before it changes anything. " +
			"Without one, the images an earlier update replaced are gone from this machine")
	}

	// ── 1. Check everything that can be checked, changing nothing ───────────
	if err := w.checkImages(ctx, p); err != nil {
		return err
	}
	if err := w.checkStack(p); err != nil {
		return err
	}
	archive, info, err := w.chooseData(p, o)
	if err != nil {
		return err
	}
	var only []string
	if archive != "" {
		for _, s := range info.Manifest.Services {
			if s != "config" {
				only = append(only, s)
			}
		}
		if err := w.checkRestoreRoom(info, only); err != nil {
			return err
		}
	}

	w.printPlan(ctx, p, archive, info, o.SoftwareOnly, resuming)
	if !o.Yes {
		if !o.Interactive {
			return errors.New("fp rollback stops the stack: run it in a terminal, or pass --yes")
		}
		fmt.Fprint(w.stdout, "Type 'rollback' to continue: ")
		line, _ := bufio.NewReader(o.Stdin).ReadString('\n')
		if strings.TrimSpace(line) != "rollback" {
			return errors.New("aborted, and nothing was changed")
		}
	}

	if !resuming {
		j = &journal{
			Stamp: p.Stamp, Phase: phaseFence, StartedAt: w.now().UTC(),
			Archive: archive, SoftwareOnly: o.SoftwareOnly,
			Displaced: w.runningImages(ctx, p),
			Aside:     filepath.Join(p.dir, "replaced-"+w.now().Format("20060102-150405")),
		}
		if err := os.MkdirAll(j.Aside, 0o700); err != nil {
			return err
		}
		// Logs go with the containers. Keep the new software's before they do:
		// they are what a report of the failed update needs.
		w.saveLogs(ctx, p, filepath.Join(j.Aside, "logs"))
		if err := writeGuard(w.home, j); err != nil {
			return fmt.Errorf("cannot begin the rollback: %w (nothing was changed)", err)
		}
	}
	unfinished := func(what string, err error) error {
		return fmt.Errorf("%s: %w. The rollback has not finished and nothing can start on half-placed data: run fp rollback again to finish it", what, err)
	}
	reached := func(phase string) bool { return phaseOrder[j.Phase] > phaseOrder[phase] }
	advance := func(phase string) error {
		j.Phase = phase
		return writeGuard(w.home, j)
	}
	profiles := pointProfiles(w.profiles(), p)

	// ── 2. Remove the containers ────────────────────────────────────────────
	fmt.Fprintln(w.stdout, "Removing the containers, so the newer software cannot start again …")
	if err := w.removeContainers(ctx, p, profiles); err != nil {
		return unfinished("removing the containers", err)
	}

	// ── 3 and 4. compose.yml off its path, the rest back ────────────────────
	if !reached(phaseStack) {
		if err := advance(phaseStack); err != nil {
			return unfinished("recording progress", err)
		}
		if err := w.placeStack(ctx, p, j, o.SoftwareOnly); err != nil {
			return unfinished("putting the stack files back", err)
		}
	}

	// ── 5. Place the data ───────────────────────────────────────────────────
	env := w.loadEnv(w.home)
	marker := ""
	restoringCore := false
	var asides []string
	if !reached(phaseData) {
		if err := advance(phaseData); err != nil {
			return unfinished("recording progress", err)
		}
		if archive != "" {
			fmt.Fprintf(w.stdout, "Placing the data from %s …\n", archive)
			asides, err = w.restore(ctx, env, archive, databackup.RestoreOptions{
				Only: only,
				Warn: func(s string) { fmt.Fprintf(w.stderr, "⚠ %s\n", s) },
			})
			if err != nil {
				return unfinished("placing the data", err)
			}
			// The files are back. The database's record goes back through its
			// own server, the kept one, started alone.
			dbAside, err := w.placeDatabase(ctx, p, env, archive, info, profiles)
			if err != nil {
				return unfinished("placing the database", err)
			}
			if dbAside != "" {
				asides = append(asides, dbAside)
			}
		} else if !p.has(databaseService) {
			// The older software reads its records from the services' files, and
			// the newer renamed those it copied into the database.
			if n := databackup.RestoreLegacyStoreFiles(env, p.CreatedAt.UTC().Format(databackup.MoveStampLayout)); n > 0 {
				fmt.Fprintf(w.stdout, "%d file(s) the newer software had copied into its database are back under their own names, as they were at the update.\n", n)
			}
		}
	}
	for _, s := range only {
		if s == "core" {
			restoringCore = true
		}
	}
	if resuming {
		asides = w.findAsides(env)
	}
	if restoringCore {
		if m, err := w.markCore(env); err != nil {
			fmt.Fprintf(w.stderr, "⚠ fp rollback cannot check that Core reads the restored data: %v\n", err)
		} else {
			marker = m
		}
	}

	// ── 6. compose.yml back, last ───────────────────────────────────────────
	if !reached(phaseArm) {
		if err := advance(phaseArm); err != nil {
			return unfinished("recording progress", err)
		}
	}
	if err := w.placeFile(p, composeFile); err != nil {
		return unfinished("putting compose.yml back", err)
	}
	// Only the older software can start now, on data that is fully in place.
	if err := os.Remove(guardPath(w.home)); err != nil {
		return err
	}

	// ── 7. Start, and check what started ────────────────────────────────────
	now := w.now().UTC()
	p.RolledBackAt = &now
	if err := w.savePoint(p); err != nil {
		fmt.Fprintf(w.stderr, "⚠ %v\n", err)
	}
	fmt.Fprintln(w.stdout, "Starting the older software …")
	if err := w.compose(ctx, w.stdout, w.stderr, profiles, "up", "-d"); err != nil {
		w.printAsides(asides, j.Aside)
		return fmt.Errorf("the software and the data are back in place, but the stack did not start: %w. See fp logs, then fp start", err)
	}
	if marker != "" {
		err := w.verifyCore(ctx, env, marker, w.stdout)
		var stale *databackup.StaleCoreViewError
		switch {
		case errors.As(err, &stale):
			w.printAsides(asides, j.Aside)
			return err
		case err != nil:
			fmt.Fprintf(w.stderr, "⚠ fp rollback could not check that Core reads the restored data: %v\n", err)
		default:
			w.unmarkCore(env, marker)
		}
	}
	if bad := w.waitHealthy(ctx, p, w.healthDeadline); bad != "" {
		w.printAsides(asides, j.Aside)
		return fmt.Errorf("the software and the data are back in place, but the stack is not healthy: %s. See fp logs", bad)
	}
	if err := w.checkRunning(ctx, p); err != nil {
		w.printAsides(asides, j.Aside)
		return err
	}
	w.removeDisplaced(ctx, p, j.Displaced)

	fmt.Fprintln(w.stdout, "\nRunning again:")
	for _, s := range p.Services {
		fmt.Fprintf(w.stdout, "  %-11s %s\n", s.Name, versionOf(s))
	}
	if o.SoftwareOnly {
		fmt.Fprintln(w.stdout, "The data was left as the newer software left it. Nothing has checked that the older software reads it correctly.")
	} else if c := info.Manifest.Core; archive != "" && c != nil && c.Mode == databackup.CoreConfig {
		fmt.Fprintln(w.stdout, "Core's data directory was left as it is: the point holds no history, and nothing was put back into it.")
	}
	w.printAsides(asides, j.Aside)
	fmt.Fprintln(w.stdout, "fp update still sees the newer version as an update. fp update --apply goes forward again and takes a new point.")
	fmt.Fprintln(w.stdout, "Rollback complete.")
	return nil
}

// databaseService is the compose service, and the archive's name, of the
// stack's database.
const databaseService = "postgres"

// placeDatabase loads the archive's database dump, when the archive has one
// and the software being returned to runs a database.
//
// compose.yml is off its path at this point, so nothing can start. The
// database is the one exception, and a safe one: it is started alone
// (--no-deps), from the point's own compose.yml and so from the kept image,
// and it reads no service's files. The services that use it stay removed
// until the dump is in and compose.yml is back.
//
// The database in place is renamed, never dropped (databackup.RestorePostgres),
// and a second run after an interruption does the same again from the start.
func (w world) placeDatabase(ctx context.Context, p *Point, env databackup.Env, archive string,
	info databackup.ArchiveInfo, profiles []string) (string, error) {
	inArchive := false
	for _, s := range info.Manifest.Services {
		inArchive = inArchive || s == databaseService
	}
	inPoint := false
	for _, s := range p.Services {
		inPoint = inPoint || s.Name == databaseService
	}
	switch {
	case !inArchive && !inPoint:
		return "", nil
	case !inArchive:
		// The software being returned to keeps records in the database, and
		// this archive has none of it: the database stays as the newer
		// software left it.
		fmt.Fprintf(w.stderr, "⚠ %s holds no database dump: the database is left as the newer software left it.\n", archive)
		return "", nil
	case !inPoint || !env.PostgresEnabled:
		// The software being returned to runs no database, so there is
		// nowhere to load the dump and nothing that would read it.
		fmt.Fprintln(w.stderr, "⚠ The archive holds a database dump, but the software being returned to runs no database: the dump is not loaded.")
		return "", nil
	}
	fmt.Fprintln(w.stdout, "Placing the database: starting it alone, from the kept image …")
	args := []string{"-f", filepath.Join(p.dir, stackDir, composeFile), "--project-directory", w.home,
		"up", "-d", "--no-deps", databaseService}
	if err := w.compose(ctx, w.stdout, w.stderr, profiles, args...); err != nil {
		return "", fmt.Errorf("starting the database: %w", err)
	}
	if !w.waitDB(ctx, w.healthDeadline) {
		return "", errors.New("the database did not become healthy (docker logs falconpulsar-postgres)")
	}
	aside, err := w.restoreDB(ctx, env, archive)
	if err != nil {
		return "", err
	}
	// restoreDB's answer already names the database and how to drop it.
	return aside, nil
}

func versionOf(s Service) string {
	if s.Version != "" {
		return s.Version
	}
	return s.ImageID
}

// pointProfiles makes sure compose sees every service the point holds. A
// --profile flag replaces COMPOSE_PROFILES from .env, so a Command Center enabled
// only that way would otherwise be left out of `up`.
func pointProfiles(base []string, p *Point) []string {
	out := append([]string{}, base...)
	has := func(name string) bool {
		for i := 0; i+1 < len(out); i += 2 {
			if out[i+1] == name {
				return true
			}
		}
		return false
	}
	for _, s := range p.Services {
		if s.Name == "copilot" && !has("copilot") {
			out = append(out, "--profile", "copilot")
		}
	}
	return out
}

// has reports whether the point's stack ran the service.
func (p *Point) has(service string) bool {
	for _, s := range p.Services {
		if s.Name == service {
			return true
		}
	}
	return false
}

// checkImages proves every image of the point is still here, and is the image
// the point recorded, before anything is touched.
func (w world) checkImages(ctx context.Context, p *Point) error {
	for _, s := range p.Services {
		id, err := w.docker(ctx, "image", "inspect", "--format", "{{.Id}}", s.KeepTag)
		if err != nil {
			return fmt.Errorf("the kept image %s is gone, so point %s cannot bring %s back (nothing was changed)", s.KeepTag, p.Stamp, s.Name)
		}
		if id = strings.TrimSpace(id); id != s.ImageID {
			return fmt.Errorf("the tag %s now names %s, not the %s the point recorded (nothing was changed)", s.KeepTag, id, s.ImageID)
		}
	}
	return nil
}

func (w world) checkStack(p *Point) error {
	for _, f := range p.Stack {
		sum, err := fileSHA256(filepath.Join(p.dir, stackDir, f.Name))
		if err != nil {
			return fmt.Errorf("point %s has lost %s: %w (nothing was changed)", p.Stamp, f.Name, err)
		}
		if sum != f.SHA256 {
			return fmt.Errorf("point %s holds a different %s than it recorded (nothing was changed)", p.Stamp, f.Name)
		}
	}
	return nil
}

// chooseData decides where the data comes from, and reads the chosen archive to
// its end: one that is damaged must be found before the containers go.
func (w world) chooseData(p *Point, o ReturnOptions) (string, databackup.ArchiveInfo, error) {
	if o.SoftwareOnly {
		return "", databackup.ArchiveInfo{}, nil
	}
	archive := o.DataFile
	if archive == "" && p.Data != nil {
		archive = p.Data.Archive
	}
	if archive == "" {
		why := p.NoDataWhy
		if why == "" {
			why = "it holds no data archive"
		}
		return "", databackup.ArchiveInfo{}, fmt.Errorf("point %s cannot return the data: %s. Name an archive made before the update "+
			"(fp rollback --data <file>), or pass --software-only to run the older software on the data as the newer software left it "+
			"(nothing was changed)%s", p.Stamp, why, moveBackupHint(w.home))
	}
	info, err := w.inspect(archive)
	if err != nil {
		return "", info, fmt.Errorf("the archive %s cannot be used: %w (nothing was changed)", archive, err)
	}
	return archive, info, nil
}

// checkRestoreRoom: a restore sets aside what it replaces, so it needs room for
// everything it writes. Roots reporting the same free space are taken to be one
// disk.
func (w world) checkRestoreRoom(info databackup.ArchiveInfo, only []string) error {
	env := w.loadEnv(w.home)
	roots := map[string]string{"core": env.CoreDir, "gateway": env.GatewayDir, "engine": env.EngineDir, "copilot": env.CopilotDir}
	need := map[int64]int64{}
	where := map[int64]string{}
	for _, s := range only {
		root, ok := roots[s]
		if !ok {
			continue
		}
		probe := root
		if _, err := os.Stat(probe); err != nil {
			probe = filepath.Dir(probe)
		}
		free, err := w.free(probe)
		if err != nil {
			continue
		}
		need[free] += info.ServiceBytes[s]
		where[free] = probe
	}
	for free, n := range need {
		if free < n {
			return fmt.Errorf("restoring needs %s on the disk of %s and it has %s free. The data it replaces goes aside rather than being deleted, so it needs room for all of it (nothing was changed)",
				HumanBytes(n), where[free], HumanBytes(free))
		}
	}
	return nil
}

func (w world) printPlan(ctx context.Context, p *Point, archive string, info databackup.ArchiveInfo, softwareOnly, resuming bool) {
	if resuming {
		fmt.Fprintf(w.stdout, "A rollback to point %s did not finish. This finishes it.\n", p.Stamp)
	}
	fmt.Fprintf(w.stdout, "Rollback point %s, taken before the update of %s.\n", p.Stamp, p.CreatedAt.Local().Format("2006-01-02 15:04"))
	if p.RolledBackAt != nil {
		fmt.Fprintf(w.stdout, "This point was already rolled back to at %s; doing it again discards what was written since then.\n", p.RolledBackAt.Local().Format("2006-01-02 15:04"))
	}
	fmt.Fprintln(w.stdout, "Software goes back to:")
	for _, s := range p.Services {
		now := ""
		if id, err := w.docker(ctx, "container", "inspect", "--format", `{{index .Config.Labels "org.opencontainers.image.version"}}`, s.Container); err == nil {
			now = strings.TrimSpace(id)
		}
		if now != "" {
			fmt.Fprintf(w.stdout, "  %-11s %s   (running now: %s)\n", s.Name, versionOf(s), now)
		} else {
			fmt.Fprintf(w.stdout, "  %-11s %s\n", s.Name, versionOf(s))
		}
	}
	switch {
	case softwareOnly:
		fmt.Fprintln(w.stdout, "Data stays as it is, as the newer software left it. If the newer software changed a database, the older software may refuse it or misread it.")
	default:
		fmt.Fprintf(w.stdout, "Data goes back to the archive of %s:\n  %s\n", info.Manifest.CreatedAt, archive)
		fmt.Fprintf(w.stdout, "  Holds: %s\n", strings.Join(info.Manifest.Services, ", "))
		if c := info.Manifest.Core; c != nil && c.Mode == databackup.CoreConfig {
			fmt.Fprintln(w.stdout, "  Core's data directory is not touched: its series, its settings and its history stay as they are now.")
			fmt.Fprintln(w.stdout, "  If this update replaced Core, the older Core starts on the data as the newer Core left it.")
		} else if info.Manifest.Core != nil && !info.Manifest.Core.Captured() {
			fmt.Fprintf(w.stdout, "  ⚠ It does not hold Core's data (%s): Core's directory stays as the newer software left it.\n", info.Manifest.Core.Reason)
		}
		fmt.Fprintln(w.stdout, "  What was written after that moment (points, conversations, settings) leaves the running stack.")
		fmt.Fprintln(w.stdout, "  It goes aside as *.pre-restore-* and is not deleted, but the older software is not expected to read it.")
	}
	fmt.Fprintln(w.stdout, "The stack stops now and comes back on the older software.")
}

// runningImages lists the images the stack runs now, for removal afterwards.
func (w world) runningImages(ctx context.Context, p *Point) []string {
	seen := map[string]bool{}
	var out []string
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for _, s := range p.Services {
		add(w.imageOf(ctx, s.Container, s.Ref))
		add(w.refImage(ctx, s.Ref))
	}
	return out
}

func (w world) saveLogs(ctx context.Context, p *Point, dir string) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	for _, s := range p.Services {
		_ = w.logsTo(ctx, s.Container, filepath.Join(dir, s.Name+".log"))
	}
}

// removeContainers is the fence. Stopped is not enough: a stopped container can
// be started on the restored data with the image it was created from. Names are
// fixed by compose, so the check is by name, and it also covers a container
// compose does not list (Command Center enabled only through COMPOSE_PROFILES,
// for one).
func (w world) removeContainers(ctx context.Context, p *Point, profiles []string) error {
	if _, err := os.Stat(filepath.Join(w.home, composeFile)); err == nil {
		// Core gets time to close: Docker's default 10 s SIGKILLs a long final
		// checkpoint. The others do not need it, and any that ignores SIGTERM
		// would use all of it for nothing (Command Center does, as of 0.1.74).
		// Errors are not fatal here; the check below decides.
		if cfg, err := w.readCompose(ctx, profiles); err == nil {
			var others []string
			for name := range cfg.Services {
				if name != "core" {
					others = append(others, name)
				}
			}
			sort.Strings(others)
			if len(others) > 0 {
				_ = w.compose(ctx, w.stdout, w.stderr, profiles, append([]string{"stop", "-t", "20"}, others...)...)
			}
		}
		_ = w.compose(ctx, w.stdout, w.stderr, profiles, "stop", "-t", "180")
		_ = w.compose(ctx, w.stdout, w.stderr, profiles, "rm", "-f")
	}
	names := map[string]bool{
		"falconpulsar-core": true, "falconpulsar-ui": true, "falconpulsar-ai-gateway": true,
		"falconpulsar-ai-engine": true, "falconpulsar-copilot": true,
	}
	for _, s := range p.Services {
		names[s.Container] = true
	}
	for name := range names {
		if _, err := w.docker(ctx, "container", "inspect", "--format", "{{.Id}}", name); err != nil {
			continue
		}
		_, _ = w.docker(ctx, "stop", "-t", "180", name)
		if _, err := w.docker(ctx, "rm", "-f", name); err != nil {
			return fmt.Errorf("%s could not be removed: %w", name, err)
		}
		if _, err := w.docker(ctx, "container", "inspect", "--format", "{{.Id}}", name); err == nil {
			return fmt.Errorf("%s still exists", name)
		}
	}
	return ctx.Err()
}

// placeStack takes compose.yml off its path, then puts the other stack files and
// the image refs back. A rollback that resumes finds some of this done already;
// each step leaves the same result when run twice.
func (w world) placeStack(ctx context.Context, p *Point, j *journal, softwareOnly bool) error {
	if err := os.MkdirAll(j.Aside, 0o700); err != nil {
		return err
	}
	current := filepath.Join(w.home, composeFile)
	if st, err := os.Stat(current); err == nil && st.Mode().IsRegular() {
		if err := os.Rename(current, filepath.Join(j.Aside, composeFile)); err != nil {
			return err
		}
		syncDir(w.home)
	}
	autoUpdate := false
	for _, f := range p.Stack {
		if f.Name == composeFile {
			continue
		}
		cur := filepath.Join(w.home, f.Name)
		if sum, err := fileSHA256(cur); err == nil && sum != f.SHA256 {
			if err := copyFileSync(cur, filepath.Join(j.Aside, f.Name), 0o600); err != nil {
				return err
			}
		}
		if f.Name == envFile {
			if softwareOnly {
				// The data stays, so the secrets the data was written with stay:
				// a newer key may be the only one Core still accepts. Only what
				// names the images goes back.
				if err := w.applyImagePins(filepath.Join(p.dir, stackDir, envFile)); err != nil {
					return err
				}
				continue
			}
		}
		if err := w.placeFile(p, f.Name); err != nil {
			return err
		}
	}
	if mode := envFileValue(filepath.Join(w.home, envFile), "FP_UPDATE_MODE"); strings.EqualFold(mode, "auto") {
		autoUpdate = true
	}
	if autoUpdate {
		// Automatic mode would put the newer software back at the next check.
		if err := w.setEnv("FP_UPDATE_MODE", "manual"); err != nil {
			return err
		}
		fmt.Fprintln(w.stdout, "FP_UPDATE_MODE was auto and is now manual, or the next check would apply the same update again. fp update mode auto turns it back on.")
	}
	for _, s := range p.Services {
		if _, err := w.docker(ctx, "tag", s.KeepTag, s.Ref); err != nil {
			return fmt.Errorf("point %s at the kept image: %w", s.Ref, err)
		}
	}
	return nil
}

// placeFile puts one kept stack file back with its recorded mode and owner.
func (w world) placeFile(p *Point, name string) error {
	var rec *StackFile
	for i := range p.Stack {
		if p.Stack[i].Name == name {
			rec = &p.Stack[i]
		}
	}
	if rec == nil {
		return fmt.Errorf("point %s does not hold %s", p.Stamp, name)
	}
	dst := filepath.Join(w.home, name)
	// docker invents a missing bind source as a directory; an earlier broken
	// install can have left one where this file belongs.
	if st, err := os.Lstat(dst); err == nil && st.IsDir() {
		if err := os.RemoveAll(dst); err != nil {
			return err
		}
	}
	tmp := dst + ".rollback-tmp"
	defer os.Remove(tmp)
	if err := copyFileSync(filepath.Join(p.dir, stackDir, name), tmp, os.FileMode(rec.Mode)); err != nil {
		return err
	}
	if os.Geteuid() == 0 && rec.UID >= 0 {
		_ = os.Lchown(tmp, rec.UID, rec.GID)
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	syncDir(w.home)
	return nil
}

// applyImagePins copies only what chooses the images from the kept .env.
func (w world) applyImagePins(kept string) error {
	for _, key := range []string{"FP_REGISTRY", "FP_VERSION", "FP_COPILOT_IMAGE_TAG"} {
		want := envFileValue(kept, key)
		have := envFileValue(filepath.Join(w.home, envFile), key)
		if want == have {
			continue
		}
		if err := w.setEnv(key, want); err != nil {
			return err
		}
	}
	return nil
}

func envFileValue(path, key string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	value := ""
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == key {
			value = strings.Trim(strings.TrimSpace(v), `"'`) // the last one wins, as in compose
		}
	}
	return value
}

// checkRunning proves each container runs the image the point recorded.
func (w world) checkRunning(ctx context.Context, p *Point) error {
	for _, s := range p.Services {
		id, err := w.docker(ctx, "container", "inspect", "--format", "{{.Image}}", s.Container)
		if err != nil {
			return fmt.Errorf("%s did not come back: %w", s.Container, err)
		}
		if id = strings.TrimSpace(id); id != s.ImageID {
			return fmt.Errorf("%s runs %s, not the %s the point recorded", s.Container, id, s.ImageID)
		}
	}
	return nil
}

// removeDisplaced removes the newer images once the older software is healthy,
// only if nothing tags them any more. The registry still holds them.
func (w world) removeDisplaced(ctx context.Context, p *Point, displaced []string) {
	kept := map[string]bool{}
	for _, s := range p.Services {
		kept[s.ImageID] = true
	}
	removed := 0
	for _, id := range displaced {
		if kept[id] {
			continue
		}
		tags, err := w.docker(ctx, "image", "inspect", "--format", "{{len .RepoTags}}", id)
		if err != nil || strings.TrimSpace(tags) != "0" {
			continue
		}
		if _, err := w.docker(ctx, "image", "rm", id); err == nil {
			removed++
		}
	}
	if removed > 0 {
		fmt.Fprintf(w.stdout, "Removed %d newer image(s). fp update --apply pulls the update again if you want it.\n", removed)
	}
}

// findAsides lists set-aside copies, for a rollback that resumed and so lost the
// list the first attempt had.
func (w world) findAsides(env databackup.Env) []string {
	var out []string
	for _, root := range []string{env.CoreDir, env.GatewayDir, env.EngineDir, env.CopilotDir} {
		if root == "" {
			continue
		}
		if m, err := filepath.Glob(root + ".pre-restore-*"); err == nil {
			out = append(out, m...)
		}
		if m, err := filepath.Glob(filepath.Join(root, "*.pre-restore-*")); err == nil {
			out = append(out, m...)
		}
		if m, err := filepath.Glob(filepath.Join(root, ".pre-restore-*")); err == nil {
			out = append(out, m...)
		}
	}
	return out
}

func (w world) printAsides(asides []string, stackAside string) {
	if len(asides) > 0 {
		fmt.Fprintln(w.stdout, "Set aside, not deleted (written by the newer software; delete when satisfied):")
		for _, a := range asides {
			fmt.Fprintln(w.stdout, "  "+a)
		}
	}
	if stackAside != "" {
		fmt.Fprintf(w.stdout, "The newer stack files and container logs: %s\n", stackAside)
	}
}

// ── fp rollback --list / --forget ───────────────────────────────────────────

// List prints the points on this machine.
func List(stdout, stderr io.Writer) error {
	w := realWorld(stdout, stderr)
	all, err := w.points()
	if err != nil {
		return err
	}
	if j, _ := readGuard(w.home); j != nil {
		fmt.Fprintf(stdout, "A rollback to point %s did not finish. Run fp rollback to finish it.\n\n", j.Stamp)
	}
	if len(all) == 0 {
		fmt.Fprintln(stdout, "No rollback point. fp update --apply takes one before it changes anything.")
		return nil
	}
	for _, p := range all {
		fmt.Fprintf(stdout, "%s  %s\n", p.Stamp, p.State)
		for _, s := range p.Services {
			fmt.Fprintf(stdout, "  %-11s %s\n", s.Name, versionOf(s))
		}
		fmt.Fprintf(stdout, "  images      up to %s, tagged :%s%s\n", HumanBytes(p.ImageBytes()), TagPrefix, p.Stamp)
		if p.Data != nil {
			fmt.Fprintf(stdout, "  data        %s, %s, from %s\n", p.Data.Archive, HumanBytes(p.Data.Bytes), p.Data.CreatedAt)
		} else {
			fmt.Fprintf(stdout, "  data        none: %s\n", p.NoDataWhy)
		}
		if p.UpdateError != "" {
			fmt.Fprintf(stdout, "  update      failed: %s\n", p.UpdateError)
		}
		if p.RolledBackAt != nil {
			fmt.Fprintf(stdout, "  rolled back %s\n", p.RolledBackAt.Local().Format("2006-01-02 15:04"))
		}
	}
	return nil
}

// Summary is the one line `fp update` shows about the way back; "" when none.
func Summary() string {
	w := realWorld(io.Discard, io.Discard)
	if j, _ := readGuard(w.home); j != nil {
		return "A rollback did not finish. Run fp rollback to finish it."
	}
	p, err := w.newest("")
	if err != nil || p == nil {
		return ""
	}
	data := "software and data"
	if p.Data == nil {
		data = "software only, no data archive"
	}
	return fmt.Sprintf("Way back: fp rollback returns to the point of %s (%s).", p.CreatedAt.Local().Format("2006-01-02 15:04"), data)
}

// Forget removes every point: its tags, the images nothing else tags, the stack
// copies and the archive. Set-aside data is not part of a point and stays.
func Forget(ctx context.Context, yes, interactive bool, stdin io.Reader, stdout, stderr io.Writer) error {
	w := realWorld(stdout, stderr)
	if j, _ := readGuard(w.home); j != nil {
		return fmt.Errorf("a rollback to point %s did not finish: finish it first (fp rollback)", j.Stamp)
	}
	all, err := w.points()
	if err != nil {
		return err
	}
	if len(all) == 0 {
		fmt.Fprintln(stdout, "No rollback point to remove.")
		return nil
	}
	for _, p := range all {
		size := int64(0)
		if p.Data != nil {
			size = p.Data.Bytes
		}
		fmt.Fprintf(stdout, "Point %s: images up to %s, data archive %s.\n", p.Stamp, HumanBytes(p.ImageBytes()), HumanBytes(size))
	}
	fmt.Fprintln(stdout, "Removing gives that space back, and there is no way back from the last update afterwards.")
	if !yes {
		if !interactive {
			return errors.New("run it in a terminal, or pass --yes")
		}
		fmt.Fprint(stdout, "Type 'forget' to continue: ")
		line, _ := bufio.NewReader(stdin).ReadString('\n')
		if strings.TrimSpace(line) != "forget" {
			return errors.New("aborted, and nothing was changed")
		}
	}
	var freed int64
	for _, p := range all {
		freed += w.drop(ctx, p)
	}
	fmt.Fprintf(stdout, "Removed. %s of files freed, plus the images.\n", HumanBytes(freed))
	return nil
}

// moveBackupHint names the archive the installer made before the services'
// records moved into the database, when there is one: on a machine with no
// backup key it is the only archive from before that update.
func moveBackupHint(home string) string {
	found, _ := filepath.Glob(filepath.Join(home, "backups", "before-database-*.tar.gz"))
	files, _ := filepath.Glob(filepath.Join(home, "backups", "files-before-database-*.tar.gz"))
	found = append(found, files...)
	if len(found) == 0 {
		return ""
	}
	made := func(path string) string { // the time in the name
		_, stamp, _ := strings.Cut(filepath.Base(path), "before-database-")
		return stamp
	}
	sort.Slice(found, func(i, j int) bool { return made(found[i]) < made(found[j]) })
	newest := found[len(found)-1]
	st, err := os.Stat(newest)
	if err != nil {
		return ""
	}
	how := ""
	if strings.HasPrefix(filepath.Base(newest), "files-") {
		how = "; a plain tar, not for --data or fp restore: tar -C / -xzf unpacks it in place"
	}
	return fmt.Sprintf(". An archive made before the services' records moved into the database is here: %s (made %s; it holds those records, not Core's data%s)",
		newest, st.ModTime().Format("2006-01-02 15:04"), how)
}
