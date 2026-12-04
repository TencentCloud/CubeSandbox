// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package buildstep

import (
	"context"
	"io"
	"strings"
	"testing"
)

func TestReportWithoutReporterIsNoop(t *testing.T) {
	Report(context.Background(), "apply", UnitLayers, 1, 2)
	r := strings.NewReader("abc")
	if got := Reader(context.Background(), "upload", r, 3); got != io.Reader(r) {
		t.Fatal("Reader must return the original reader when no reporter is set")
	}
}

func TestReaderReportsBytesRead(t *testing.T) {
	var got []Progress
	ctx := WithReporter(context.Background(), func(p Progress) { got = append(got, p) })

	data, err := io.ReadAll(Reader(ctx, "upload", strings.NewReader("hello world"), 11))
	if err != nil || string(data) != "hello world" {
		t.Fatalf("ReadAll = %q, %v", data, err)
	}
	if len(got) < 2 {
		t.Fatalf("want a start and at least one read update, got %+v", got)
	}
	if first := got[0]; first.Done != 0 || first.Total != 11 || first.Unit != UnitBytes {
		t.Fatalf("first update = %+v", first)
	}
	if last := got[len(got)-1]; last.Step != "upload" || last.Done != 11 || last.Total != 11 {
		t.Fatalf("last update = %+v", last)
	}
}
