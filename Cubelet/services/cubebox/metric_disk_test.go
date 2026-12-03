// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import "testing"

func TestDataDiskPathFollowsCubeboxRoot(t *testing.T) {
	if got := (*local)(nil).dataDiskPath(); got != cubeletDataDiskPath {
		t.Fatalf("nil local: dataDiskPath() = %q, want %q", got, cubeletDataDiskPath)
	}
	if got := (&local{}).dataDiskPath(); got != cubeletDataDiskPath {
		t.Fatalf("no config: dataDiskPath() = %q, want %q", got, cubeletDataDiskPath)
	}
	root := t.TempDir()
	if got := (&local{config: &CubeConfig{RootPath: root}}).dataDiskPath(); got != root {
		t.Fatalf("configured root: dataDiskPath() = %q, want %q", got, root)
	}
}
