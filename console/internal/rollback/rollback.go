// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

// Package rollback is the way back from `fp update --apply`.
//
// A backup alone does not undo an update. The update removes the images it
// replaced, a registry keeps only a release or two, and the images are not all
// there is to the software: compose.yml, nginx.conf and .env change with it.
// `fp restore` puts data back under the containers it finds, so a new Gateway
// starts on the old data and may migrate it again.
//
// So an update first takes a POINT, $FP_HOME/rollback/<stamp>/:
//
//	point.json   what ran: per service its ref, image ID and version
//	stack/       compose.yml, nginx.conf, .env and every other stack file
//	data.tar.gz  an `fp backup` archive of the data, made before the pull
//
// and tags each running image <repo>:fp-before-<stamp>, which is what keeps it
// on the disk through the update (both update paths leave a tagged image
// alone). One point is kept. The next update that changes something replaces
// it, once that update is healthy.
//
// `fp rollback` returns the software and the data together. Its order is the
// point of it. New software must never run on restored data, and nothing may
// start while the data is half placed:
//
//  1. Check everything that can be checked, changing nothing.
//  2. REMOVE the containers. A stopped container can be started, by `fp start`,
//     a tray or a person; one that does not exist cannot.
//  3. Take compose.yml off its path. From here no `docker compose up` can
//     create a container at all, whoever runs it.
//  4. Put .env and the other stack files back, and point the refs compose
//     resolves at the old images.
//  5. Place the data.
//  6. Put compose.yml back, last. Only the old software can start now.
//  7. Start, then check that each container runs the recorded image and that
//     Core reads the restored directory.
//
// A rollback that dies in steps 2-5 leaves IN_PROGRESS beside the points and no
// compose.yml. `fp start` says what happened, and `fp rollback` finishes it.
//
// What replaced data goes aside as *.pre-restore-* and is never deleted, the
// same as fp restore. The older software cannot be expected to read it.
package rollback

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

const (
	schemaVersion = 1
	// TagPrefix starts every tag a point puts on an image.
	TagPrefix   = "fp-before-"
	pointFile   = "point.json"
	stackDir    = "stack"
	archiveName = "data.tar.gz"
	composeFile = "compose.yml"
	envFile     = ".env"
)

// State is how far a point got.
type State string

const (
	// StateCapturing: being taken. Not usable; an interrupted one is removed
	// by the next update.
	StateCapturing State = "capturing"
	// StateArmed: complete, and the update it was taken for is running or died
	// without saying how it went. Usable.
	StateArmed State = "armed"
	// StateApplied: the update changed something and the stack came up healthy.
	StateApplied State = "applied"
	// StateUpdateFailed: the update changed something and failed, or the stack
	// did not come up healthy.
	StateUpdateFailed State = "update-failed"
)

// Service is one service as it ran when the point was taken.
type Service struct {
	Name      string `json:"name"`
	Container string `json:"container"`
	// Ref is what compose resolves the service's image to with the point's
	// compose.yml and .env.
	Ref string `json:"ref"`
	// ImageID is the image the service actually ran, which can differ from
	// what Ref points at (a pull with no recreate).
	ImageID string   `json:"image_id"`
	Version string   `json:"version,omitempty"`
	Digests []string `json:"digests,omitempty"`
	KeepTag string   `json:"keep_tag"`
	Bytes   int64    `json:"bytes,omitempty"`
}

// StackFile is one stack file kept in the point.
type StackFile struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Mode   uint32 `json:"mode"`
	UID    int    `json:"uid"`
	GID    int    `json:"gid"`
}

// Data is the archive that goes with a point.
type Data struct {
	Archive   string            `json:"archive"`
	Bytes     int64             `json:"bytes"`
	CreatedAt string            `json:"created_at"`
	Services  []string          `json:"services"`
	Semantics map[string]string `json:"semantics,omitempty"`
	// Scope is ScopeConfig when the archive leaves Core's history out. Empty
	// (a point taken before there was a choice) is ScopeFull.
	Scope string `json:"scope,omitempty"`
}

// What a point's data archive holds.
const (
	// ScopeConfig: the database, the services' own data and a copy of Core's
	// configuration. Core's history is not in it, and a rollback leaves Core's
	// data directory as it is.
	ScopeConfig = "config"
	// ScopeFull: Core's whole data directory too.
	ScopeFull = "full"
)

// ConfigOnly reports whether the archive leaves Core's history out.
func (d *Data) ConfigOnly() bool { return d != nil && d.Scope == ScopeConfig }

// Point is a way back.
type Point struct {
	Schema    int         `json:"schema"`
	Stamp     string      `json:"stamp"`
	CreatedAt time.Time   `json:"created_at"`
	State     State       `json:"state"`
	FPVersion string      `json:"fp_version,omitempty"`
	Services  []Service   `json:"services"`
	Stack     []StackFile `json:"stack"`
	Data      *Data       `json:"data,omitempty"`
	// NoDataWhy says why a point has no archive.
	NoDataWhy   string `json:"no_data_why,omitempty"`
	UpdateError string `json:"update_error,omitempty"`
	// RolledBackAt is set once a rollback has returned to this point.
	RolledBackAt *time.Time `json:"rolled_back_at,omitempty"`

	dir string
}

// Dir is the point's directory.
func (p *Point) Dir() string { return p.dir }

func (p *Point) usable() bool { return p.State != StateCapturing }

// ImageBytes sums the size Docker reports for the kept images. Docker's figure
// counts layers images share, so it is an upper bound.
func (p *Point) ImageBytes() int64 {
	var n int64
	seen := map[string]bool{}
	for _, s := range p.Services {
		if !seen[s.ImageID] {
			seen[s.ImageID] = true
			n += s.Bytes
		}
	}
	return n
}

// world is everything this package does outside its own directory: fake it and
// the order of a rollback can be tested without a Docker daemon.
type world struct {
	home   string
	stdout io.Writer
	stderr io.Writer
	docker func(ctx context.Context, args ...string) (string, error)
	// logsTo writes a container's logs, both streams, to a file.
	logsTo  func(ctx context.Context, container, path string) error
	compose func(ctx context.Context, stdout, stderr io.Writer, profiles []string, args ...string) error
	// composeOutput returns compose's standard output.
	composeOutput func(ctx context.Context, profiles []string, args ...string) (string, error)
	backup        func(ctx context.Context, e databackup.Env, out string, o databackup.BackupOptions) (databackup.Manifest, error)
	restore       func(ctx context.Context, e databackup.Env, archive string, o databackup.RestoreOptions) ([]string, error)
	inspect       func(archive string) (databackup.ArchiveInfo, error)
	loadEnv       func(home string) databackup.Env
	free          func(path string) (int64, error)
	markCore      func(e databackup.Env) (string, error)
	unmarkCore    func(e databackup.Env, marker string)
	verifyCore    func(ctx context.Context, e databackup.Env, marker string, log io.Writer) error
	// restoreDB loads the archive's database dump into the running database
	// and returns the name the database in place was set aside under.
	restoreDB func(ctx context.Context, e databackup.Env, archive string) (string, error)
	// waitDB waits for the database's container to report healthy.
	waitDB   func(ctx context.Context, within time.Duration) bool
	setEnv   func(key, value string) error
	profiles func() []string
	now      func() time.Time
	sleep    func(context.Context, time.Duration)
	// healthDeadline bounds the wait for a stack to come up healthy.
	healthDeadline time.Duration
}

func realWorld(stdout, stderr io.Writer) world {
	return world{
		home:          actions.HomeDir(),
		stdout:        stdout,
		stderr:        stderr,
		docker:        actions.DockerOutput,
		logsTo:        actions.DockerLogsToFile,
		compose:       actions.ComposeDirect,
		composeOutput: actions.ComposeDirectOutput,
		backup:        databackup.Backup,
		restore:       databackup.Restore,
		inspect:       databackup.InspectArchive,
		loadEnv: func(home string) databackup.Env {
			e := databackup.LoadEnv(home)
			e.CoreURL = actions.RestURL()
			return e
		},
		free:       databackup.FreeBytes,
		markCore:   databackup.MarkRestoredCore,
		unmarkCore: databackup.UnmarkRestoredCore,
		verifyCore: databackup.VerifyCoreReadsRestore,
		restoreDB:  databackup.RestorePostgres,
		waitDB:     databackup.WaitPostgresHealthy,
		setEnv:     actions.SetEnvValue,
		profiles:   actions.ComposeProfileArgs,
		now:        time.Now,
		sleep: func(ctx context.Context, d time.Duration) {
			select {
			case <-ctx.Done():
			case <-time.After(d):
			}
		},
		healthDeadline: 5 * time.Minute,
	}
}

func (w world) root() string { return filepath.Join(w.home, actions.RollbackDirName) }

// ── Persistence ─────────────────────────────────────────────────────────────

func (p *Point) save() error {
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(p.dir, pointFile), data, 0o600)
}

// giveToStackOwner: fp is often run with sudo. A point left to root could not be
// read by the same fp run later as the stack's user, so it belongs to whoever
// owns the stack directory.
func (w world) giveToStackOwner(paths ...string) {
	if os.Geteuid() != 0 {
		return
	}
	st, err := os.Stat(w.home)
	if err != nil {
		return
	}
	uid, gid := fileOwner(st)
	if uid < 0 {
		return
	}
	for _, root := range paths {
		_ = filepath.WalkDir(root, func(p string, _ os.DirEntry, err error) error {
			if err == nil {
				_ = os.Lchown(p, uid, gid)
			}
			return nil
		})
	}
}

// savePoint saves a point and keeps it readable by the stack's owner.
func (w world) savePoint(p *Point) error {
	if err := p.save(); err != nil {
		return err
	}
	w.giveToStackOwner(w.root(), p.dir)
	return nil
}

// writeFileAtomic writes via a temporary file in the same directory, fsyncs it
// and renames it over path, so a crash leaves the old content or the new.
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	syncDir(filepath.Dir(path))
	return nil
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
}

func loadPoint(dir string) (*Point, error) {
	data, err := os.ReadFile(filepath.Join(dir, pointFile))
	if err != nil {
		return nil, err
	}
	var p Point
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, pointFile), err)
	}
	if p.Schema > schemaVersion {
		return nil, fmt.Errorf("%s was written by a newer fp (schema %d)", filepath.Join(dir, pointFile), p.Schema)
	}
	p.dir = dir
	return &p, nil
}

// points lists every point, newest first. A directory that is not a readable
// point is skipped: a point being written has no point.json yet.
func (w world) points() ([]*Point, error) {
	entries, err := os.ReadDir(w.root())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []*Point
	for _, en := range entries {
		if !en.IsDir() {
			continue
		}
		p, err := loadPoint(filepath.Join(w.root(), en.Name()))
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				fmt.Fprintf(w.stderr, "⚠ skipping %s: %v\n", en.Name(), err)
			}
			continue
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Stamp > out[j].Stamp })
	return out, nil
}

// newest returns the newest usable point, or the one named by stamp.
func (w world) newest(stamp string) (*Point, error) {
	all, err := w.points()
	if err != nil {
		return nil, err
	}
	for _, p := range all {
		if stamp != "" {
			if p.Stamp == stamp {
				if !p.usable() {
					return nil, fmt.Errorf("point %s was never completed", stamp)
				}
				return p, nil
			}
			continue
		}
		if p.usable() {
			return p, nil
		}
	}
	if stamp != "" {
		return nil, fmt.Errorf("no rollback point %s", stamp)
	}
	return nil, nil
}

// ── Removing a point ────────────────────────────────────────────────────────

// drop removes a point's tags, then the images nothing else tags, then its
// directory and archive. It returns what it freed outside Docker. Failures are
// reported and do not stop the rest.
func (w world) drop(ctx context.Context, p *Point) int64 {
	var freed int64
	for _, s := range p.Services {
		if s.KeepTag == "" {
			continue
		}
		if _, err := w.docker(ctx, "image", "rm", s.KeepTag); err != nil && !isNoSuchImage(err) {
			fmt.Fprintf(w.stderr, "⚠ could not remove %s: %v\n", s.KeepTag, err)
		}
	}
	if p.Data != nil && p.Data.Archive != "" && filepath.Dir(p.Data.Archive) != p.dir {
		if st, err := os.Stat(p.Data.Archive); err == nil {
			freed += st.Size()
		}
		_ = os.Remove(p.Data.Archive)
	}
	freed += treeBytes(p.dir)
	if err := os.RemoveAll(p.dir); err != nil {
		fmt.Fprintf(w.stderr, "⚠ could not remove %s: %v\n", p.dir, err)
	}
	return freed
}

func isNoSuchImage(err error) bool {
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "no such image") || strings.Contains(s, "not found")
}

// ── Reading the stack ───────────────────────────────────────────────────────

type composeService struct {
	Image         string `json:"image"`
	ContainerName string `json:"container_name"`
	Volumes       []struct {
		Type   string `json:"type"`
		Source string `json:"source"`
	} `json:"volumes"`
}

type composeConfig struct {
	Services map[string]composeService `json:"services"`
}

func (w world) readCompose(ctx context.Context, profiles []string) (composeConfig, error) {
	out, err := w.composeOutput(ctx, profiles, "config", "--format", "json")
	if err != nil {
		return composeConfig{}, fmt.Errorf("read the stack's compose configuration: %w", err)
	}
	var cfg composeConfig
	if err := json.Unmarshal([]byte(out), &cfg); err != nil {
		return composeConfig{}, fmt.Errorf("read the stack's compose configuration: %w", err)
	}
	return cfg, nil
}

// splitRef splits an image reference into repository and tag. The tag is after
// the last ':' that follows the last '/', so localhost:5000/fp/core works.
func splitRef(ref string) (repo, tag string) {
	slash := strings.LastIndex(ref, "/")
	if i := strings.LastIndex(ref, ":"); i > slash {
		return ref[:i], ref[i+1:]
	}
	return ref, ""
}

// imageOf is the image a service runs: its container's if it has one, otherwise
// what its ref points at. Empty when neither exists.
func (w world) imageOf(ctx context.Context, container, ref string) string {
	if id, err := w.docker(ctx, "container", "inspect", "--format", "{{.Image}}", container); err == nil && strings.TrimSpace(id) != "" {
		return strings.TrimSpace(id)
	}
	if id, err := w.docker(ctx, "image", "inspect", "--format", "{{.Id}}", ref); err == nil {
		return strings.TrimSpace(id)
	}
	return ""
}

func (w world) refImage(ctx context.Context, ref string) string {
	id, err := w.docker(ctx, "image", "inspect", "--format", "{{.Id}}", ref)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(id)
}

// ── Files ───────────────────────────────────────────────────────────────────

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// copyFileSync copies src to dst, fsynced, with the given mode.
func copyFileSync(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chmod(dst, mode)
}

// treeBytes sums the regular files under root, skipping what a restore set
// aside (the backup does not carry those). Unreadable entries count as nothing.
func treeBytes(root string) int64 {
	var n int64
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.Contains(d.Name(), ".pre-restore-") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}

// HumanBytes renders a byte count for a person.
func HumanBytes(n int64) string {
	const unit = 1000
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "kMGTPE"[exp])
}
