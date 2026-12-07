// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package cli

import (
	"testing"

	"github.com/falconpulsar/falconpulsar-installer/console/internal/configbackup"
)

// A release links the tag into Version and nowhere else. The backup manifest
// must name that same version: the one `fp --version` prints.
func TestBackupManifestVersionIsTheOneFpPrints(t *testing.T) {
	if Version == "" {
		t.Fatal("Version is empty")
	}
	if configbackup.Version != Version {
		t.Fatalf("configbackup.Version = %q, fp --version prints %q", configbackup.Version, Version)
	}
	if got := Root(func() error { return nil }).Version; got != Version {
		t.Fatalf("fp --version prints %q, Version is %q", got, Version)
	}
}
