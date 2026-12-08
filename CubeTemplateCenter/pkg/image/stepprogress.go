// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package image

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/buildstep"
)

// Build step names reported while the job is in BUILDING_EXT4.
const (
	StepApplyLayers = basetypes.BuildStepApplyLayers
	StepMkfs        = basetypes.BuildStepMkfs
	StepE2fsck      = basetypes.BuildStepE2fsck
	StepResize      = basetypes.BuildStepResize
	StepVerify      = basetypes.BuildStepVerify
	StepSHA256      = basetypes.BuildStepSHA256
)

var allocatedPollInterval = 2 * time.Second

// watchAllocated reports the allocated size of path as progress of step until
// stop is called. mkfs.ext4 -d prints no progress, but its output file grows
// as it copies the tree. Allocated blocks include ext4 metadata, so the report
// is capped at 99% until mkfs.ext4 exits.
func watchAllocated(ctx context.Context, step, path string, total int64) (stop func()) {
	maxDone := total * 99 / 100
	report := func() {
		var st syscall.Stat_t
		if err := syscall.Stat(path, &st); err != nil {
			return
		}
		buildstep.Report(ctx, step, buildstep.UnitBytes, min(st.Blocks*512, maxDone), total)
	}
	buildstep.Report(ctx, step, buildstep.UnitBytes, 0, total)
	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		ticker := time.NewTicker(allocatedPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				report()
			}
		}
	}()
	return func() {
		close(done)
		<-exited
	}
}

// e2fsckPassPercent is e2fsck's own weighting of passes 1-5 (pass 1 walks
// every inode and dominates).
var e2fsckPassPercent = [...]float64{0, 70, 90, 92, 95, 100}

// e2fsckPercent converts one "-C fd" line ("pass current max device") into
// an overall percentage.
func e2fsckPercent(line string) (int64, bool) {
	fields := strings.Fields(line)
	if len(fields) < 3 {
		return 0, false
	}
	pass, err1 := strconv.Atoi(fields[0])
	cur, err2 := strconv.ParseFloat(fields[1], 64)
	max, err3 := strconv.ParseFloat(fields[2], 64)
	if err1 != nil || err2 != nil || err3 != nil || pass < 1 || pass >= len(e2fsckPassPercent) || max <= 0 {
		return 0, false
	}
	lo, hi := e2fsckPassPercent[pass-1], e2fsckPassPercent[pass]
	return int64(lo + (hi-lo)*min(cur/max, 1)), true
}

// runE2fsckWithProgress runs e2fsck with its machine-readable progress on
// fd 3 and reports it as step. It returns the combined stdout/stderr.
func runE2fsckWithProgress(ctx context.Context, step, flags, device string) ([]byte, error) {
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer pr.Close()
	cmd := exec.CommandContext(ctx, "e2fsck", flags, "-C", "3", device)
	cmd.ExtraFiles = []*os.File{pw}
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	buildstep.Report(ctx, step, buildstep.UnitPercent, 0, 100)
	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		return nil, err
	}
	_ = pw.Close()
	scanned := make(chan struct{})
	go func() {
		defer close(scanned)
		scanE2fsckProgress(ctx, step, pr)
	}()
	err = cmd.Wait()
	<-scanned
	return output.Bytes(), err
}

func scanE2fsckProgress(ctx context.Context, step string, r io.Reader) {
	last := int64(-1)
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		if pct, ok := e2fsckPercent(sc.Text()); ok && pct != last {
			last = pct
			buildstep.Report(ctx, step, buildstep.UnitPercent, pct, 100)
		}
	}
}
