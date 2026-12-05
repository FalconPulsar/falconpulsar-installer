// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 FalconPulsar Contributors

package rollback

import "os"

func fileOwner(os.FileInfo) (uid, gid int) { return -1, -1 }
