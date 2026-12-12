// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package rollback

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/falconpulsar/falconpulsar-installer/console/internal/actions"
	"github.com/falconpulsar/falconpulsar-installer/console/internal/databackup"
)

// ApplyOptions are what `fp update --apply` passes.
type ApplyOptions struct {
	FPVersion string
	// NoBackup keeps the images and stack files but makes no data archive.
	NoBackup bool
	// WithHistory puts Core's whole data directory in the archive
	// (--with-history), as FP_UPDATE_ROLLBACK=full does.
	WithHistory bool
	// BackupDir holds the archive when the point's own disk cannot.
	BackupDir string
	// StopCore lets a Core without the backup lease be stopped for a cold copy.
	StopCore bool
	// PrepareBackup runs before the backup with the stack's Env; the CLI offers
	// to create the backup key here. nil = do not ask.
	PrepareBackup func(ctx context.Context, e *databackup.Env)
	// ConfirmStop asks whether Core may be stopped for a cold copy. nil = no.
	ConfirmStop func(why string) bool
	Stdout      io.Writer
	Stderr      io.Writer
}

// ModeFromEnv reads FP_UPDATE_ROLLBACK. "config" (the default) keeps images,
// stack files and an archive of the configuration: the database, the services'
// own data and a copy of Core's catalog. Core's history is left where it is, so
// the point takes the same time and room however much history a plant has.
// "full" puts Core's whole data directory in the archive too, "images" leaves
// the archive out, and "off" keeps nothing.
func ModeFromEnv() string {
	switch v := strings.ToLower(strings.TrimSpace(actions.EnvValue("FP_UPDATE_ROLLBACK"))); v {
	case "full", "images", "off":
		return v
	default:
		return ScopeConfig
	}
}

// mode is ModeFromEnv with this run's flags applied.
func (o ApplyOptions) mode() string {
	m := ModeFromEnv()
	switch {
	case m == "off":
	case o.NoBackup:
		m = "images"
	case o.WithHistory:
		m = ScopeFull
	}
	return m
}

// scopeOf is the archive a mode asks for: "" for none.
func scopeOf(mode string) string {
	if mode == ScopeConfig || mode == ScopeFull {
		return mode
	}
	return ""
}

// coreNotice is said before an update that replaces Core while the point
// leaves Core's history out.
const coreNotice = "This update replaces Core, and the rollback point leaves Core's history out. " +
	"A rollback would run the older Core on the data as the newer Core left it. " +
	"fp update --apply --with-history (or FP_UPDATE_ROLLBACK=full) keeps the history in the point too."

// Apply is `fp update --apply`: it takes a point, updates, and settles the point
// by what actually happened.
func Apply(ctx context.Context, o ApplyOptions) error {
	w := realWorld(o.Stdout, o.Stderr)
	if j, _ := readGuard(w.home); j != nil {
		return fmt.Errorf("a rollback to point %s did not finish: run fp rollback to finish it before updating", j.Stamp)
	}
	mode := o.mode()
	if mode == "off" {
		fmt.Fprintln(o.Stdout, "FP_UPDATE_ROLLBACK=off: this update keeps no way back.")
		return actions.ApplyUpdates(ctx, o.Stdout, o.Stderr)
	}

	// A backup per `fp update --apply` that changes nothing would be a long
	// wait for no reason, and would replace a good point with an identical
	// one. Only a clear "nothing to update" skips the point: a registry that
	// could not be asked, or an image with no digest to compare, might still
	// change on the pull.
	check := actions.CheckImageUpdates(ctx)
	unknown := check.AnyError
	for _, c := range check.Components {
		if c.LocalDigest == "" {
			unknown = true
		}
	}
	if !check.Any && !unknown {
		fmt.Fprintln(o.Stdout, "No image has a newer version, so no new rollback point was taken.")
		return actions.ApplyUpdates(ctx, o.Stdout, o.Stderr)
	}

	if mode == ScopeConfig {
		for _, c := range check.Components {
			if c.UpdateAvailable && strings.EqualFold(c.Name, "Core") {
				fmt.Fprintln(o.Stdout, coreNotice)
			}
		}
	}
	p, err := w.capture(ctx, o, scopeOf(mode))
	if err != nil {
		return err
	}
	updateErr := actions.ApplyUpdates(ctx, o.Stdout, o.Stderr)
	return w.settle(ctx, p, updateErr)
}

// Take is the first half of Apply, for the installer's Upgrade in place, which
// changes the stack itself: it takes a point and leaves it armed. Settle is the
// second half.
//
// The installer runs unattended and on machines whose Core has no backup key
// yet. When bestEffort is set and the data cannot be backed up, the point is
// taken without it and the output says so: the upgrade can then be undone for
// the software, not the data.
func Take(ctx context.Context, o ApplyOptions, bestEffort bool) error {
	return realWorld(o.Stdout, o.Stderr).take(ctx, o, bestEffort)
}

func (w world) take(ctx context.Context, o ApplyOptions, bestEffort bool) error {
	if j, _ := readGuard(w.home); j != nil {
		return fmt.Errorf("a rollback to point %s did not finish: run fp rollback to finish it before upgrading", j.Stamp)
	}
	mode := o.mode()
	if mode == "off" {
		fmt.Fprintln(w.stdout, "FP_UPDATE_ROLLBACK=off: this upgrade keeps no way back.")
		return nil
	}
	_, err := w.capture(ctx, o, scopeOf(mode))
	if err != nil && scopeOf(mode) != "" && bestEffort {
		fmt.Fprintf(w.stderr, "⚠ %v\n", err)
		fmt.Fprintln(w.stderr, "⚠ Taking the rollback point without the data: this upgrade can be undone for the software, not the data.")
		o.NoBackup = true
		_, err = w.capture(ctx, o, "")
	}
	return err
}

// Settle is the second half of Apply, for the installer: it finds the armed
// point Take left and records how the upgrade went. failure is empty when the
// installer finished; the stack's own health is still checked here.
func Settle(ctx context.Context, failure string, stdout, stderr io.Writer) error {
	return realWorld(stdout, stderr).settleArmed(ctx, failure)
}

func (w world) settleArmed(ctx context.Context, failure string) error {
	all, err := w.points()
	if err != nil {
		return err
	}
	var armed *Point
	for _, p := range all {
		if p.State == StateArmed && (armed == nil || p.Stamp > armed.Stamp) {
			armed = p
		}
	}
	if armed == nil {
		// Nothing was taken (FP_UPDATE_ROLLBACK=off, or an fp without Take).
		return nil
	}
	var updateErr error
	if failure != "" {
		updateErr = errors.New(failure)
	}
	err = w.settle(ctx, armed, updateErr)
	if failure != "" && err != nil && err.Error() == failure {
		// The installer already reported its own failure; the point is recorded.
		return nil
	}
	return err
}

// capture takes a point: on any failure nothing is left behind and the stack has
// not been touched.
//
// scope is what the data archive holds (ScopeConfig, ScopeFull), or "" for no
// archive.
func (w world) capture(ctx context.Context, o ApplyOptions, scope string) (_ *Point, err error) {
	withData := scope != ""
	// A point an earlier update was killed in the middle of taking.
	if earlier, _ := w.points(); len(earlier) > 0 {
		for _, old := range earlier {
			if old.State == StateCapturing {
				w.drop(ctx, old)
			}
		}
	}
	profiles := w.profiles()
	cfg, err := w.readCompose(ctx, profiles)
	if err != nil {
		return nil, fmt.Errorf("%w (nothing was changed)", err)
	}
	now := w.now()
	p := &Point{
		Schema:    schemaVersion,
		Stamp:     now.Format("20060102-150405"),
		CreatedAt: now.UTC(),
		State:     StateCapturing,
		FPVersion: o.FPVersion,
		dir:       filepath.Join(w.root(), now.Format("20060102-150405")),
	}

	names := make([]string, 0, len(cfg.Services))
	for name := range cfg.Services {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		svc := cfg.Services[name]
		id := w.imageOf(ctx, svc.ContainerName, svc.Image)
		if id == "" {
			fmt.Fprintf(w.stderr, "⚠ %s has no local image yet, so the point cannot bring it back\n", name)
			continue
		}
		repo, _ := splitRef(svc.Image)
		s := Service{
			Name: name, Container: svc.ContainerName, Ref: svc.Image, ImageID: id,
			KeepTag: repo + ":" + TagPrefix + p.Stamp,
		}
		s.Version, s.Digests, s.Bytes = w.imageFacts(ctx, id)
		p.Services = append(p.Services, s)
	}
	if len(p.Services) == 0 {
		return nil, errors.New("no service of this stack has a local image, so there is nothing to go back to (nothing was changed)")
	}

	archive := ""
	if withData {
		dir := o.BackupDir
		if dir == "" {
			dir = p.dir
		} else if dir, err = filepath.Abs(dir); err != nil {
			return nil, err
		}
		archive = filepath.Join(dir, archiveName)
		if o.BackupDir != "" {
			archive = filepath.Join(dir, "falconpulsar-before-update-"+p.Stamp+".tar.gz")
		}
		probe := dir
		if _, err := os.Stat(probe); err != nil {
			probe = w.home
		}
		if err := w.checkArchiveRoom(probe, scope); err != nil {
			return nil, err
		}
	}
	if err := w.checkDockerRoom(ctx, p); err != nil {
		return nil, err
	}

	// The point's own folder comes first. When it cannot be made nothing of
	// the point exists yet, so there is nothing to clean up and nothing to
	// warn about; a folder made halfway is taken back quietly.
	if err := os.MkdirAll(filepath.Join(p.dir, stackDir), 0o700); err != nil {
		_ = os.RemoveAll(p.dir)
		return nil, w.cannotKeep(p.dir, err)
	}
	// From here there is something to clean up.
	defer func() {
		if err != nil {
			w.drop(context.WithoutCancel(ctx), p)
		}
	}()
	_ = os.Chmod(w.root(), 0o700)
	_ = os.Chmod(p.dir, 0o700)
	if err := w.copyStack(p, cfg); err != nil {
		return nil, fmt.Errorf("keep the stack files: %w (nothing was changed)", err)
	}
	if err := w.savePoint(p); err != nil {
		return nil, err
	}
	for _, s := range p.Services {
		if _, err := w.docker(ctx, "tag", s.ImageID, s.KeepTag); err != nil {
			return nil, fmt.Errorf("tag %s: %w (nothing was changed)", s.KeepTag, err)
		}
	}
	fmt.Fprintf(w.stdout, "Rollback point %s: kept the running images as :%s%s and the stack files.\n", p.Stamp, TagPrefix, p.Stamp)

	if withData {
		if err := w.captureData(ctx, p, archive, scope, o); err != nil {
			return nil, err
		}
	} else {
		p.NoDataWhy = "this update ran with no data backup (--no-backup or FP_UPDATE_ROLLBACK=images)"
		fmt.Fprintf(w.stdout, "No data backup: %s.\n", p.NoDataWhy)
	}
	p.State = StateArmed
	if err := w.savePoint(p); err != nil {
		return nil, err
	}
	if p.Data != nil {
		w.giveToStackOwner(p.Data.Archive)
	}
	return p, nil
}

func (w world) captureData(ctx context.Context, p *Point, archive, scope string, o ApplyOptions) error {
	configOnly := scope == ScopeConfig
	env := w.loadEnv(w.home)
	if o.PrepareBackup != nil {
		o.PrepareBackup(ctx, &env)
	}
	if err := os.MkdirAll(filepath.Dir(archive), 0o700); err != nil {
		return err
	}
	bo := databackup.BackupOptions{StopCore: o.StopCore, ConfirmStop: o.ConfirmStop, Log: w.stderr}
	if configOnly {
		// Core is never stopped for a copy that nothing puts back.
		bo = databackup.BackupOptions{CoreConfigOnly: true, Log: w.stderr}
		fmt.Fprintf(w.stdout, "Backing up the configuration to %s, so an update can be undone with it. Core's history stays where it is …\n", archive)
	} else {
		fmt.Fprintf(w.stdout, "Backing up the data to %s, so an update can be undone with it …\n", archive)
	}
	start := w.now()
	man, err := w.backup(ctx, env, archive, bo)
	var notCaptured *databackup.CoreNotCapturedError
	if configOnly && errors.As(err, &notCaptured) {
		// Everything a rollback puts back is in the archive. The copy of
		// Core's catalog is for a recovery by hand, and an update does not
		// wait on it.
		fmt.Fprintf(w.stderr, "⚠ The point holds no copy of Core's catalog (%s). A rollback does not need it.\n", notCaptured.Reason)
		err = nil
	}
	if errors.As(err, &notCaptured) {
		_ = os.Remove(archive)
		return fmt.Errorf("the update did not start, and nothing was changed: Core's data could not be backed up (%s). "+
			"Run fp backup once in a terminal (it offers to create the backup key), or pass --stop-core to stop Core for a cold copy, "+
			"or --no-backup to update with a way back for the software but not the data", notCaptured.Reason)
	}
	if err != nil {
		_ = os.Remove(archive)
		return fmt.Errorf("the update did not start, and nothing was changed: the data backup failed: %w. "+
			"--no-backup updates with a way back for the software but not the data", err)
	}
	st, err := os.Stat(archive)
	if err != nil {
		return err
	}
	p.Data = &Data{
		Archive: archive, Bytes: st.Size(), CreatedAt: man.CreatedAt,
		Services: man.Services, Semantics: man.Semantics, Scope: scope,
	}
	fmt.Fprintf(w.stdout, "Backup done: %s in %s.\n", HumanBytes(st.Size()), w.now().Sub(start).Round(time.Second))
	return nil
}

// copyStack keeps every stack file: the ones the installer manages, and any file
// the compose configuration mounts from the stack directory.
func (w world) copyStack(p *Point, cfg composeConfig) error {
	names := map[string]bool{}
	for _, n := range []string{
		composeFile, envFile, "nginx.conf", "gateway.yaml", "auth-policy.json",
		"engine-seccomp.json", "engine-seccomp.LICENSE", "engine-seccomp.source",
	} {
		names[n] = true
	}
	home := filepath.Clean(w.home)
	for _, svc := range cfg.Services {
		for _, v := range svc.Volumes {
			if v.Type != "bind" || filepath.Dir(filepath.Clean(v.Source)) != home {
				continue
			}
			if st, err := os.Stat(v.Source); err == nil && st.Mode().IsRegular() {
				names[filepath.Base(v.Source)] = true
			}
		}
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	for _, name := range sorted {
		src := filepath.Join(w.home, name)
		st, err := os.Stat(src)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() {
			continue
		}
		dst := filepath.Join(p.dir, stackDir, name)
		if err := copyFileSync(src, dst, 0o600); err != nil {
			return err
		}
		sum, err := fileSHA256(dst)
		if err != nil {
			return err
		}
		uid, gid := fileOwner(st)
		p.Stack = append(p.Stack, StackFile{Name: name, SHA256: sum, Mode: uint32(st.Mode().Perm()), UID: uid, GID: gid})
	}
	syncDir(filepath.Join(p.dir, stackDir))
	if !hasStackFile(p, composeFile) {
		return errors.New("the stack has no " + composeFile)
	}
	return nil
}

func hasStackFile(p *Point, name string) bool {
	for _, f := range p.Stack {
		if f.Name == name {
			return true
		}
	}
	return false
}

func (w world) imageFacts(ctx context.Context, id string) (version string, digests []string, bytes int64) {
	out, err := w.docker(ctx, "image", "inspect", "--format",
		`{{index .Config.Labels "org.opencontainers.image.version"}}|{{json .RepoDigests}}|{{.Size}}`, id)
	if err != nil {
		return "", nil, 0
	}
	parts := strings.SplitN(strings.TrimSpace(out), "|", 3)
	if len(parts) != 3 {
		return "", nil, 0
	}
	_ = json.Unmarshal([]byte(parts[1]), &digests)
	bytes, _ = strconv.ParseInt(parts[2], 10, 64)
	return strings.TrimSpace(parts[0]), digests, bytes
}

// checkArchiveRoom refuses a backup that cannot fit. Core's files are already
// compressed, so the archive is taken to be as large as the data.
//
// A configuration-only archive holds Core's meta/ and none of its history.
func (w world) checkArchiveRoom(dir, scope string) error {
	env := w.loadEnv(w.home)
	core := env.CoreDir
	if scope == ScopeConfig {
		core = filepath.Join(env.CoreDir, "meta")
	}
	var need int64
	for _, root := range []string{core, env.GatewayDir, env.EngineDir, env.CopilotDir} {
		need += treeBytes(root)
	}
	free, err := w.free(dir)
	if err != nil {
		return nil // not measurable here: the backup itself will say if it runs out
	}
	margin := need/10 + 1<<30
	if free < need+margin {
		return fmt.Errorf("the update did not start, and nothing was changed: the data backup needs about %s and %s has %s free. "+
			"--backup-dir <path> writes it to another disk; --no-backup updates with a way back for the software but not the data",
			HumanBytes(need+margin), dir, HumanBytes(free))
	}
	return nil
}

// checkDockerRoom stops an update that would fill Docker's disk. The images this
// point keeps stay on that disk beside the new ones, and a full disk takes
// Docker, and the stack, down with it. It runs df from an image the stack
// already has, so it sees Docker's own disk, inside Docker Desktop's VM too. Not
// measurable means not checked: the update's own pull will say if it runs out.
func (w world) checkDockerRoom(ctx context.Context, p *Point) error {
	free, ok := w.dockerFree(ctx, p)
	if !ok {
		return nil
	}
	need := p.ImageBytes() + 2<<30
	if free < need {
		hint := "free space in Docker"
		if existing, _ := w.points(); len(existing) > 0 {
			hint = "fp rollback --forget gives back the previous point's images, or free space in Docker"
		}
		return fmt.Errorf("the update did not start, and nothing was changed: Docker's disk has %s free and the update's new images need about %s beside the ones this point keeps: %s",
			HumanBytes(free), HumanBytes(need), hint)
	}
	return nil
}

func (w world) dockerFree(ctx context.Context, p *Point) (int64, bool) {
	for _, s := range p.Services {
		out, err := w.docker(ctx, "run", "--rm", "--pull", "never", "--network", "none", "--entrypoint", "df", s.ImageID, "-Pk", "/")
		if err != nil {
			continue
		}
		lines := strings.Split(strings.TrimSpace(out), "\n")
		fields := strings.Fields(lines[len(lines)-1])
		if len(fields) < 4 {
			continue
		}
		if kb, err := strconv.ParseInt(fields[3], 10, 64); err == nil {
			return kb * 1024, true
		}
	}
	return 0, false
}

// settle decides what the point is, now that the update has run.
func (w world) settle(ctx context.Context, p *Point, updateErr error) error {
	// The caller's context may be what ended the update; settling is short and
	// it must still run.
	ctx = context.WithoutCancel(ctx)
	changed := w.anythingChanged(ctx, p)
	if !changed {
		fmt.Fprintf(w.stdout, "Nothing changed, so point %s was dropped and any earlier point stays.\n", p.Stamp)
		w.drop(ctx, p)
		return updateErr
	}
	if updateErr == nil {
		if bad := w.waitHealthy(ctx, p, w.healthDeadline); bad != "" {
			updateErr = fmt.Errorf("the stack did not come up healthy: %s", bad)
		}
	}
	if updateErr != nil {
		p.State = StateUpdateFailed
		p.UpdateError = updateErr.Error()
		if err := w.savePoint(p); err != nil {
			fmt.Fprintf(w.stderr, "⚠ %v\n", err)
		}
		if w.servicesChanged(ctx, p) {
			fmt.Fprintf(w.stderr, "\nThe update failed. Its way back is ready: fp rollback (point %s).\n", p.Stamp)
		} else {
			// Only the stack's files changed (a setting fp adds to .env, say):
			// the services were not touched, so there is nothing to roll back
			// from but those files.
			fmt.Fprintf(w.stderr, "\nThe update failed before any service changed: they still run what they ran. Point %s keeps the stack's files as they were; fp rollback puts them back if needed.\n", p.Stamp)
		}
		return updateErr
	}

	p.State = StateApplied
	if err := w.savePoint(p); err != nil {
		return err
	}
	// The stack is healthy on the new software, so the older points can go.
	all, err := w.points()
	if err != nil {
		fmt.Fprintf(w.stderr, "⚠ %v\n", err)
	}
	for _, old := range all {
		if old.Stamp != p.Stamp {
			fmt.Fprintf(w.stdout, "Removing older rollback point %s.\n", old.Stamp)
			w.drop(ctx, old)
		}
	}
	w.printKept(p)
	return nil
}

// anythingChanged compares the service images and stack files with the point.
func (w world) anythingChanged(ctx context.Context, p *Point) bool {
	if w.servicesChanged(ctx, p) {
		return true
	}
	for _, f := range p.Stack {
		sum, err := fileSHA256(filepath.Join(w.home, f.Name))
		if err != nil || sum != f.SHA256 {
			return true
		}
	}
	return false
}

// servicesChanged reports whether a service's container or its image changed
// since the point was taken.
func (w world) servicesChanged(ctx context.Context, p *Point) bool {
	for _, s := range p.Services {
		if id := w.imageOf(ctx, s.Container, s.Ref); id != s.ImageID {
			return true
		}
		if id := w.refImage(ctx, s.Ref); id != s.ImageID {
			return true
		}
	}
	return false
}

func (w world) printKept(p *Point) {
	fmt.Fprintf(w.stdout, "\nThe way back from this update: fp rollback (point %s).\n", p.Stamp)
	fmt.Fprintf(w.stdout, "  It keeps up to %s of images", HumanBytes(p.ImageBytes()))
	if p.Data != nil {
		what := "data"
		if p.Data.ConfigOnly() {
			what = "configuration"
		}
		fmt.Fprintf(w.stdout, " and a %s %s archive", HumanBytes(p.Data.Bytes), what)
	}
	fmt.Fprintln(w.stdout, " until the next update replaces it.")
	if p.Data == nil {
		fmt.Fprintf(w.stdout, "  No data archive: %s.\n", p.NoDataWhy)
	}
	if p.Data.ConfigOnly() {
		fmt.Fprintln(w.stdout, "  Core's history is not in it: a rollback leaves Core's data directory as it is.")
	}
	fmt.Fprintln(w.stdout, "  fp rollback --forget gives that disk space back and gives up the way back.")
}

// waitHealthy waits for every service of the point to be running and healthy. It
// returns "" when they are, or says which is not.
func (w world) waitHealthy(ctx context.Context, p *Point, within time.Duration) string {
	deadline := w.now().Add(within)
	for {
		bad := ""
		for _, s := range p.Services {
			state, err := w.docker(ctx, "container", "inspect", "--format",
				`{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}`, s.Container)
			state = strings.TrimSpace(state)
			if err != nil {
				state = "missing"
			}
			if state != "running healthy" && state != "running none" {
				bad = s.Container + " is " + state
				break
			}
		}
		if bad == "" {
			return ""
		}
		if !w.now().Before(deadline) || ctx.Err() != nil {
			return bad
		}
		w.sleep(ctx, 3*time.Second)
	}
}
