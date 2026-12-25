// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"errors"
	"fmt"
	"strings"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/memfp"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
)

// fingerprintMemoryObjectFn is the test hook around fingerprintMemoryObject
// (same pattern as pauseMemoryStatfs): unit tests stub the real filesystem
// reads out with a name-derived value while still exercising the gate logic.
var fingerprintMemoryObjectFn = fingerprintMemoryObject

// errNoMemoryDevicePath marks a memory object that has no local device path
// to fingerprint — a catalog-only object. It is deliberately distinct from a
// fingerprint failure: "cannot verify" must not be conflated with "changed".
var errNoMemoryDevicePath = errors.New("no device path for memory object")

// fingerprintMemoryObject fingerprints a memory base object's device path.
// Catalog-only objects without a local path return an error wrapping
// errNoMemoryDevicePath; callers decide per gate what an unverifiable object
// means.
func fingerprintMemoryObject(obj *storage.CowSnapshotObject) (string, error) {
	if obj == nil || strings.TrimSpace(obj.DevPath) == "" {
		name := "<nil>"
		if obj != nil {
			name = obj.Name
		}
		return "", fmt.Errorf("%w %s", errNoMemoryDevicePath, name)
	}
	return memfp.FingerprintPath(obj.DevPath)
}

// checkMemoryBaseFingerprint verifies a capture base against the fingerprint
// recorded in the sandbox's memory lineage (G1, the pause/commit tier gate).
//
// Three outcomes, deliberately distinct:
//
//   - no local device path: the object is catalog-only (cubestor resolves
//     bases by name, because attaching a device just to fingerprint it would
//     create an attachment with no VM owner). "Cannot verify" is not proof
//     of change, so the tier is kept and the clone attempt itself validates
//     the base. Treating unverifiable as mismatch here would permanently
//     disable the incremental ladder on backends that never expose device
//     paths.
//   - a fingerprint failure on an existing path, or a confirmed mismatch
//     against the recorded value: skip the base tier so the capture ladder
//     falls through to a self-contained sparse-full destination — the
//     "base changed, fall back to the default safe path" contract.
//   - a missing record: trust-on-first-use. The returned current fingerprint
//     lets the caller persist it into the lineage binding so every later
//     capture compares against it. Legacy rows (created before fingerprints
//     existed) are therefore guarded from their first verified capture
//     onward.
func checkMemoryBaseFingerprint(
	stepLog *log.CubeWrapperLogEntry,
	label string,
	obj *storage.CowSnapshotObject,
	recorded string,
) (current string, ok bool) {
	current, err := fingerprintMemoryObjectFn(obj)
	if err != nil {
		if errors.Is(err, errNoMemoryDevicePath) {
			stepLog.Infof("pause memory artifact: %s has no local device path; keeping tier without fingerprint verification", label)
			return "", true
		}
		stepLog.Warnf("pause memory artifact: cannot fingerprint %s (%v); treating as mismatch and skipping base tier", label, err)
		return "", false
	}
	if strings.TrimSpace(recorded) == "" {
		stepLog.Warnf("pause memory artifact: %s has no recorded fingerprint; trust-on-first-use records %s", label, current)
		return current, true
	}
	if current != strings.TrimSpace(recorded) {
		stepLog.Warnf("pause memory artifact: %s fingerprint mismatch (recorded %s, current %s); base volume changed since its fingerprint was recorded, skipping base tier", label, recorded, current)
		return current, false
	}
	return current, true
}

// createRestoreMemoryFingerprint fingerprints the memory volume Create just
// resolved for the restore (R1). It is the trusted moment: this volume's
// content is what the VM is about to map, so every later incremental capture
// or overlay restore that reuses it as a base must match this fingerprint.
// Empty (no path, non-cow backends) means "no fingerprint"; errors mean
// "unrecorded", never "fail the create" — restore-attach refusal for a
// tampered package is the storage layer's job (snapshot catalog check).
func createRestoreMemoryFingerprint(restoreMemoryVolURL string) string {
	path := strings.TrimSpace(restoreMemoryVolURL)
	path = strings.TrimPrefix(path, "file://")
	if path == "" {
		return ""
	}
	fp, err := memfp.FingerprintPath(path)
	if err != nil {
		return ""
	}
	return fp
}
