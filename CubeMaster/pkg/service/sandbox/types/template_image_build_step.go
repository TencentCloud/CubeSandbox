// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package types

import "fmt"

// BuildStepText renders the running build step for humans, e.g.
// "apply 24/73 layers (32%)", "mkfs 4.1GiB/7.8GiB (52%)" or "e2fsck 63%".
// It returns "" when no step is being reported.
func (j *TemplateImageJobInfo) BuildStepText() string {
	if j == nil || j.BuildStep == "" {
		return ""
	}
	done, total := j.BuildStepDone, j.BuildStepTotal
	if total <= 0 {
		return j.BuildStep
	}
	done = min(max(done, 0), total)
	pct := done * 100 / total
	switch j.BuildStepUnit {
	case "percent":
		return fmt.Sprintf("%s %d%%", j.BuildStep, pct)
	case "bytes":
		return fmt.Sprintf("%s %s/%s (%d%%)", j.BuildStep, formatStepBytes(done), formatStepBytes(total), pct)
	case "":
		return fmt.Sprintf("%s %d/%d (%d%%)", j.BuildStep, done, total, pct)
	default:
		return fmt.Sprintf("%s %d/%d %s (%d%%)", j.BuildStep, done, total, j.BuildStepUnit, pct)
	}
}

func formatStepBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
