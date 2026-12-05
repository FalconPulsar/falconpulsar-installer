// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package cleanup

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/falconpulsar/falconpulsar-installer/console/internal/rollback"
)

// Options is one run of `fp cleanup`.
type Options struct {
	// Apply removes; without it the run only lists.
	Apply       bool
	Yes         bool
	Interactive bool
	OlderThan   time.Duration
	Stdin       io.Reader
	Stdout      io.Writer
	Stderr      io.Writer
}

// Run lists what was kept and, with Apply, removes what may be removed.
func (w World) Run(ctx context.Context, o Options) error {
	// A rollback that was interrupted is still using what was set aside.
	if _, err := os.Lstat(filepath.Join(w.Home, "rollback", "IN_PROGRESS")); err == nil {
		return errors.New("a rollback was interrupted and has not finished: run fp rollback first, then fp cleanup")
	}
	items, err := w.Find(ctx, o.OlderThan)
	if err != nil {
		fmt.Fprintln(o.Stderr, "warning:", err)
	}
	if len(items) == 0 {
		fmt.Fprintln(o.Stdout, "Nothing was kept that fp cleanup knows of.")
		return nil
	}

	var removable []Item
	var removableBytes, keptBytes int64
	now := w.Now()
	last := Kind("")
	for _, it := range items {
		if it.Kind != last {
			fmt.Fprintf(o.Stdout, "\n%s\n", titleOf(it.Kind))
			last = it.Kind
		}
		verdict := "can be removed"
		if it.KeepWhy != "" {
			verdict = "stays: " + it.KeepWhy
			keptBytes += it.Bytes
		} else {
			removable = append(removable, it)
			removableBytes += it.Bytes
		}
		fmt.Fprintf(o.Stdout, "  %s\n      %s, kept %s ago — %s\n", it.Name(), rollback.HumanBytes(it.Bytes), age(now.Sub(it.When)), verdict)
	}
	fmt.Fprintf(o.Stdout, "\n%d can be removed (%s); %d stay (%s).\n",
		len(removable), rollback.HumanBytes(removableBytes), len(items)-len(removable), rollback.HumanBytes(keptBytes))

	if !o.Apply {
		if len(removable) > 0 {
			fmt.Fprintln(o.Stdout, "Nothing was removed. Run fp cleanup --apply to remove them.")
		}
		return nil
	}
	if len(removable) == 0 {
		return nil
	}
	if !o.Yes {
		if !o.Interactive {
			return errors.New("run it in a terminal, or pass --yes")
		}
		fmt.Fprintf(o.Stderr, "Remove these %d? They cannot be brought back. [y/N] ", len(removable))
		line, _ := bufio.NewReader(o.Stdin).ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
			fmt.Fprintln(o.Stdout, "Nothing was removed.")
			return nil
		}
	}
	n, bytes, err := w.Remove(ctx, removable)
	fmt.Fprintf(o.Stdout, "Removed %d (%s).\n", n, rollback.HumanBytes(bytes))
	return err
}

func titleOf(k Kind) string {
	switch k {
	case KindMigrated:
		return "Files whose record moved into the database"
	case KindMoveBackup:
		return "Backups made before the move into the database"
	case KindAside:
		return "Set aside by fp restore or fp rollback"
	case KindAsideInDB:
		return "Set aside inside the database"
	}
	return string(k)
}
