// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package rollback

import (
	"errors"
	"fmt"
	"io/fs"

	"github.com/falconpulsar/falconpulsar-installer/console/internal/actions"
)

// cannotKeep is the refusal for a point whose folder could not be made.
//
// The usual cause is an fp run by an account that does not own the stack's
// folder: the rollback folder is the owner's alone (0700), so another account
// can neither read it nor write in it. That refusal names who owns the folder,
// who is running fp, and the line to type so that fp runs as the stack's
// account, and not as root (actions.Runner).
func (w world) cannotKeep(dir string, err error) error {
	r, ok := actions.CurrentRunner(w.home)
	return refusalFor(r, ok, w.root(), dir, err)
}

func refusalFor(r actions.Runner, known bool, root, dir string, err error) error {
	if errors.Is(err, fs.ErrPermission) && known && r.MyUID > 0 && r.Mismatch() {
		return fmt.Errorf("cannot keep a rollback point: %s belongs to %s, and this fp runs as %s. "+
			"Run the update as %s, not as root:\n\n    %s\n\n(nothing was changed)",
			root, r.Owner, r.Me, r.Owner, r.AsOwner("update --apply"))
	}
	return fmt.Errorf("cannot keep a rollback point in %s: %w (nothing was changed)", dir, err)
}
