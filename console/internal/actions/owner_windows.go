// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package actions

import "os"

// ownerUID: Windows has no such number, and no install made with sudo.
func ownerUID(os.FileInfo) int { return -1 }
