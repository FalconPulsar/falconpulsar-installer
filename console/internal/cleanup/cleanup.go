// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

// Package cleanup is `fp cleanup`: it finds what earlier operations kept on
// purpose and nothing ever removes, and removes what its operator chooses.
//
// Four kinds of thing are kept that way:
//
//   - a service's SQLite file after its record moved into the database,
//     renamed <name>.migrated-<UTC time>;
//   - the archive the installer made before that move,
//     backups/before-database-<UTC time>.tar.gz;
//   - what `fp restore` and `fp rollback` replaced, set aside as
//     *.pre-restore-<time> beside the data;
//   - a database or schema those two set aside, <name>_pre_restore_<time>.
//
// Rollback points are not here: `fp rollback --forget` owns them.
//
// Nothing is removed unless asked, and three rules decide what may be:
//
//   - A renamed SQLite file may go only when the database says it holds that
//     service's record, and the service is not reading a file of that name
//     again (after a rollback across the move it is). When the database
//     cannot be asked, the file stays.
//   - Nothing younger than the age given (seven days unless said otherwise)
//     may go: the days after an update are when its way back is wanted.
//   - A name is removed only if it has the exact form the code that made it
//     gives it.
package cleanup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/falconpulsar/falconpulsar-installer/console/internal/databackup"
)

// Kind says what an item is.
type Kind string

const (
	KindMigrated   Kind = "file moved into the database"
	KindMoveBackup Kind = "backup made before the move"
	KindAside      Kind = "set aside by a restore or rollback"
	KindAsideInDB  Kind = "set aside in the database"
)

// Item is one thing that was kept.
type Item struct {
	Kind Kind
	// Path is the file or folder; empty for an item in the database.
	Path string
	// InDatabase is set for an item in the database.
	InDatabase *databackup.AsideInDatabase
	Bytes      int64
	// When is when it was kept: the time in its name, else its last change.
	When time.Time
	// KeepWhy is empty when the item may be removed, else why it may not.
	KeepWhy string
}

// Name is what to show for the item.
func (i Item) Name() string {
	if i.InDatabase != nil {
		return i.InDatabase.Kind + " " + i.InDatabase.Name
	}
	return i.Path
}

// World is what Find and Remove need of the machine; tests stand in for it.
type World struct {
	Env  databackup.Env
	Home string
	Now  func() time.Time
	// Copies asks the database which services' records it holds.
	Copies func(ctx context.Context, e databackup.Env) (databackup.DatabaseCopies, error)
	// DatabaseRunning reports whether the database can be asked.
	DatabaseRunning func(ctx context.Context, e databackup.Env) bool
	AsidesInDB      func(ctx context.Context, e databackup.Env) ([]databackup.AsideInDatabase, error)
	DropInDB        func(ctx context.Context, e databackup.Env, a databackup.AsideInDatabase) error
}

// Real is the World of this machine's stack.
func Real(home string) World {
	return World{
		Env: databackup.LoadEnv(home), Home: home, Now: time.Now,
		Copies:          databackup.ReadDatabaseCopies,
		DatabaseRunning: databackup.PostgresRunning,
		AsidesInDB:      databackup.AsidesInDatabase,
		DropInDB:        databackup.DropAsideInDatabase,
	}
}

var (
	// store.db.migrated-20261204T124033Z, and the journal renamed beside it
	// (store.db.migrated-20261204T124033Z-wal).
	migratedName = regexp.MustCompile(`\.migrated-(\d{8}T\d{6}Z)(-wal|-shm|-journal)?$`)
	moveBackup   = regexp.MustCompile(`^(?:files-)?before-database-(\d{8}T\d{6}Z)\.tar\.gz$`)
	// data.pre-restore-20261204-124033, ai_config.db.pre-restore-…, and
	// .pre-restore-… inside a data folder that is a mount point.
	asideName = regexp.MustCompile(`\.pre-restore-(\d{8}-\d{6})(-\d{1,3})?$`)
)

func stampTime(layout, stamp string) time.Time {
	t, _ := time.ParseInLocation(layout, stamp, time.UTC)
	return t
}

// Find lists everything that was kept. Each item says whether it may be
// removed now; olderThan is the least age for that.
func (w World) Find(ctx context.Context, olderThan time.Duration) ([]Item, error) {
	var items []Item
	now := w.Now()
	tooYoung := func(when time.Time) string {
		if olderThan > 0 && now.Sub(when) < olderThan {
			return fmt.Sprintf("kept %s ago, which is less than %s", age(now.Sub(when)), age(olderThan))
		}
		return ""
	}

	// ── Files whose record moved into the database ──────────────────────────
	dbUp := w.Env.PostgresEnabled && w.DatabaseRunning(ctx, w.Env)
	var copies databackup.DatabaseCopies
	copiesErr := fmt.Errorf("this stack runs no database")
	if w.Env.PostgresEnabled {
		copiesErr = fmt.Errorf("the database is not running")
	}
	if dbUp {
		copies, copiesErr = w.Copies(ctx, w.Env)
	}
	for _, store := range databackup.LegacyStores(w.Env) {
		kept, _ := filepath.Glob(store.Path + ".migrated-*")
		sort.Strings(kept)
		for _, path := range kept {
			m := migratedName.FindStringSubmatch(path)
			st, err := os.Lstat(path)
			if m == nil || err != nil || !st.Mode().IsRegular() {
				continue
			}
			it := Item{Kind: KindMigrated, Path: path, Bytes: st.Size(), When: stampTime("20060102T150405Z", m[1])}
			switch {
			case copiesErr != nil:
				it.KeepWhy = "the database could not be asked whether it holds this record (" + copiesErr.Error() + ")"
			case exists(store.Path):
				it.KeepWhy = filepath.Base(store.Path) + " is there under its own name again, so the service may be reading files"
			case len(copies.AlreadyCopied([]databackup.LegacyStore{store})) == 0:
				it.KeepWhy = "the database does not hold this service's record"
			default:
				it.KeepWhy = tooYoung(it.When)
			}
			items = append(items, it)
		}
	}

	// ── The archive made before the move ────────────────────────────────────
	backups, _ := os.ReadDir(filepath.Join(w.Home, "backups"))
	for _, entry := range backups {
		m := moveBackup.FindStringSubmatch(entry.Name())
		info, err := entry.Info()
		if m == nil || err != nil || !info.Mode().IsRegular() {
			continue
		}
		when := stampTime("20060102T150405Z", m[1])
		items = append(items, Item{Kind: KindMoveBackup, Path: filepath.Join(w.Home, "backups", entry.Name()),
			Bytes: info.Size(), When: when, KeepWhy: tooYoung(when)})
	}

	// ── What a restore or a rollback set aside, beside the data ─────────────
	seen := map[string]bool{}
	for _, root := range []string{w.Env.CoreDir, w.Env.GatewayDir, w.Env.EngineDir, w.Env.CopilotDir} {
		if root == "" {
			continue
		}
		var found []string
		for _, pattern := range []string{root + ".pre-restore-*", filepath.Join(root, "*.pre-restore-*"), filepath.Join(root, ".pre-restore-*")} {
			m, _ := filepath.Glob(pattern)
			found = append(found, m...)
		}
		sort.Strings(found)
		for _, path := range found {
			m := asideName.FindStringSubmatch(path)
			st, err := os.Lstat(path)
			if m == nil || err != nil || seen[path] || st.Mode()&os.ModeSymlink != 0 {
				continue
			}
			seen[path] = true
			when := stampTime("20060102-150405", m[1])
			if when.IsZero() {
				when = st.ModTime()
			}
			items = append(items, Item{Kind: KindAside, Path: path, Bytes: treeBytes(path), When: when, KeepWhy: tooYoung(when)})
		}
	}

	// ── What they set aside in the database ─────────────────────────────────
	if dbUp {
		asides, err := w.AsidesInDB(ctx, w.Env)
		if err != nil {
			return items, fmt.Errorf("the database could not be asked what it has set aside: %w", err)
		}
		for i := range asides {
			a := asides[i]
			items = append(items, Item{Kind: KindAsideInDB, InDatabase: &a, Bytes: a.Bytes, When: a.SetAsideAt, KeepWhy: tooYoung(a.SetAsideAt)})
		}
	}
	return items, nil
}

// Remove removes the items that may be removed and returns how many went and
// how many bytes that gave back. It stops at the first failure.
func (w World) Remove(ctx context.Context, items []Item) (int, int64, error) {
	n, bytes := 0, int64(0)
	for _, it := range items {
		if it.KeepWhy != "" {
			continue
		}
		if it.InDatabase != nil {
			if err := w.DropInDB(ctx, w.Env, *it.InDatabase); err != nil {
				return n, bytes, fmt.Errorf("%s: %w", it.Name(), err)
			}
		} else {
			// Again, at the moment of removal: the path has one of the three
			// forms, is not a link, and is where Find found it.
			st, err := os.Lstat(it.Path)
			if err != nil {
				return n, bytes, err
			}
			if st.Mode()&os.ModeSymlink != 0 || !(migratedName.MatchString(it.Path) || asideName.MatchString(it.Path) ||
				moveBackup.MatchString(filepath.Base(it.Path))) {
				return n, bytes, fmt.Errorf("%s is not something fp cleanup removes", it.Path)
			}
			if err := os.RemoveAll(it.Path); err != nil {
				return n, bytes, err
			}
		}
		n++
		bytes += it.Bytes
	}
	return n, bytes, nil
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// treeBytes sums the regular files under path, which may be one file.
func treeBytes(path string) int64 {
	var total int64
	_ = filepath.WalkDir(path, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if info, err := d.Info(); err == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total
}

func age(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	case d >= 2*time.Hour:
		return fmt.Sprintf("%d hours", int(d.Hours()))
	default:
		return fmt.Sprintf("%d minutes", int(d.Minutes()))
	}
}

// ParseAge reads "7d", "36h" or "0".
func ParseAge(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "0" {
		return 0, nil
	}
	if strings.HasSuffix(s, "d") {
		var days int
		if _, err := fmt.Sscanf(s, "%dd", &days); err != nil || days < 0 || fmt.Sprintf("%dd", days) != s {
			return 0, fmt.Errorf("%q is not an age: write 7d, 36h or 0", s)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("%q is not an age: write 7d, 36h or 0", s)
	}
	return d, nil
}
