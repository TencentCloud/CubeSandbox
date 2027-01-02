// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package cubebox

import (
	"google.golang.org/protobuf/proto"
	"testing"
)

// Optional sizes must preserve a measured zero through the RPC wire format.
func TestSnapshotStorageUsagePresence(t *testing.T) {
	zero := uint64(0)
	before := &GetLocalSnapshotResponse{Storage: &SnapshotStorageUsage{RootfsAllocatedSizeBytes: &zero, AllocationSemantics: "referenced"}}
	data, err := proto.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}
	var after GetLocalSnapshotResponse
	if err = proto.Unmarshal(data, &after); err != nil {
		t.Fatal(err)
	}
	if after.Storage == nil || after.Storage.RootfsAllocatedSizeBytes == nil || *after.Storage.RootfsAllocatedSizeBytes != 0 {
		t.Fatal("measured zero was lost")
	}
	if after.Storage.MemoryAllocatedSizeBytes != nil || after.Storage.TotalAllocatedSizeBytes != nil {
		t.Fatal("unknown allocation became zero")
	}
	// Old Cubelets omit the additive storage field entirely.
	data, err = proto.Marshal(&GetLocalSnapshotResponse{Snapshot: &LocalSnapshotInfo{SnapshotID: "tpl"}})
	if err != nil {
		t.Fatal(err)
	}
	if err = proto.Unmarshal(data, &after); err != nil {
		t.Fatal(err)
	}
	if after.Storage != nil {
		t.Fatal("legacy response unexpectedly has allocation")
	}
}
