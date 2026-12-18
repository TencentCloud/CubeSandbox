// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cow

import (
	"fmt"
	"strings"
)

// Backend type values carried on Master → Cubelet requests (create / pause /
// snapshot / resume). Empty means the historical default (XFS / xfscow).
//
// BackendJFS is the XFS data plane moved onto a JuiceFS mount: the same
// reflink Store, layout and package flow, with files cloned by
// copy_file_range (a metadata-only clone on JuiceFS) instead of FICLONE.
// Memory is served by the page cache and the JuiceFS block cache.
//
// BackendCubestor layers a node-local writable copy over a shared baseline
// published asynchronously by cubestord / cubestorcli.
const (
	BackendXFS      = "xfs"
	BackendJFS      = "jfs"
	BackendCubestor = "cubestor"
)

// NormalizeBackend maps request/config aliases onto BackendXFS, BackendJFS or
// BackendCubestor. Empty input defaults to BackendXFS for backward
// compatibility. The removed CubeS3lvol backend ("s3") is rejected explicitly.
func NormalizeBackend(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", BackendXFS, NameXfsCow, "cow", "cubecow", "reflink":
		return BackendXFS, nil
	case "s3":
		return "", fmt.Errorf(`backend "s3" (CubeS3lvol) was removed in v1.0.0; use %q or %q for cross-node workloads or %q for single-node`,
			BackendCubestor, BackendJFS, BackendXFS)
	case BackendJFS, "juicefs":
		return BackendJFS, nil
	case BackendCubestor:
		return BackendCubestor, nil
	default:
		return "", fmt.Errorf("unsupported cow backend %q (want %q, %q or %q)",
			raw, BackendXFS, BackendJFS, BackendCubestor)
	}
}

// IsReflinkBackend reports whether backend runs on the file-clone Store
// (xfs or jfs).
func IsReflinkBackend(backend string) bool {
	normalized, err := NormalizeBackend(backend)
	return err == nil && (normalized == BackendXFS || normalized == BackendJFS)
}
