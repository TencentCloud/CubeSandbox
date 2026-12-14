// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package webhook

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// TestTemplateBuildModeFitsLongestInstanceType pins the bound that a production
// value, not the caller, decides: producers compose the build mode as
// "remote:"/"redo:" + instance type, and an instance type may reach 128 bytes.
// A 16-byte cap rejected the whole capture before the publisher saw it, so a
// cluster with a long instance type received no build events at all, silently.
func TestTemplateBuildModeFitsLongestInstanceType(t *testing.T) {
	instanceType := strings.Repeat("x", 128)
	for _, mode := range []string{"remote:" + instanceType, "redo:" + instanceType} {
		in := captureInput(TypeTemplateBuildStarted)
		in.SandboxID = ""
		in.BuildID = "job-1"
		in.Fields = PrepareLifecycleFields(LifecycleFields{
			InstanceType: instanceType,
			BuildMode:    mode,
		})
		c, err := Capture(in)
		require.NoError(t, err)
		require.NotNil(t, c)
	}
}

// TestLifecycleFieldBounds keeps both bounds honest in the other direction: the
// composed build mode and the caller-supplied volume driver are still rejected
// one byte past their limit.
func TestLifecycleFieldBounds(t *testing.T) {
	require.NoError(t, validateFields(LifecycleFields{
		BuildMode: strings.Repeat("m", buildModeLimit),
	}))
	require.ErrorIs(t, validateFields(LifecycleFields{
		BuildMode: strings.Repeat("m", buildModeLimit+1),
	}), ErrCaptureTooLarge)

	driver := strings.Repeat("d", volumeDriverLimit)
	require.NoError(t, validateFields(LifecycleFields{VolumeDriver: driver}))
	require.ErrorIs(t, validateFields(LifecycleFields{VolumeDriver: driver + "d"}), ErrCaptureTooLarge)
}

// TestBuildFailedCarriesInstanceType covers the payload join: build.failed
// reports the same instance_type as build.started and build.completed, so a
// subscriber can correlate all three of one build.
func TestBuildFailedCarriesInstanceType(t *testing.T) {
	in := captureInput(TypeTemplateBuildFailed)
	in.SandboxID = ""
	in.BuildID = "job-1"
	in.Fields = PrepareLifecycleFields(LifecycleFields{
		SourceImageRef: "registry/img:1",
		InstanceType:   "SA2",
		BuildMode:      "remote:SA2",
		ErrorMsg:       "build boom",
	})
	c, err := Capture(in)
	require.NoError(t, err)
	e, err := Encode(c, &ProtocolEventData{
		SourceImageRef: "registry/img:1",
		InstanceType:   "SA2",
		BuildMode:      "remote:SA2",
		ErrorMsg:       "build boom",
	})
	require.NoError(t, err)
	data, ok := decodeBody(t, e)["event_data"].(map[string]any)
	require.True(t, ok, "build.failed must carry event_data")
	require.Equal(t, "SA2", data["instance_type"])
	require.Equal(t, "remote:SA2", data["build_mode"])
	require.Equal(t, "build boom", data["error_message"])
}

// TestEmptyAndZeroEventDataFieldsAreOmitted pins the encoder contract the docs
// promise: a value the producer did not carry is absent from event_data, not
// written as "" or 0.
func TestEmptyAndZeroEventDataFieldsAreOmitted(t *testing.T) {
	newCaptured := func(eventType string, fields LifecycleFields) (*CapturedEvent, *Event) {
		t.Helper()
		captured, err := Capture(CaptureInput{
			ID:         uuid.MustParse("d12727fc-ab97-43d8-80cf-556cc1215017"),
			Type:       eventType,
			Origin:     OriginLifecycle,
			TemplateID: "tpl-1",
			OccurredAt: time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC),
			Fields:     PrepareLifecycleFields(fields),
		})
		require.NoError(t, err)
		encoded, err := Encode(captured, mapLifecycle(captured))
		require.NoError(t, err)
		return captured, encoded
	}

	_, encoded := newCaptured(TypeTemplateBuildStarted, LifecycleFields{})
	require.NotContains(t, decodeBody(t, encoded), "event_data", "no field was carried, so event_data must be omitted")

	_, encoded = newCaptured(TypeTemplateBuildCompleted, LifecycleFields{ReadyNodeCount: 0, HasReadyNodeCount: true})
	data, ok := decodeBody(t, encoded)["event_data"].(map[string]any)
	require.True(t, ok)
	require.EqualValues(t, 0, data["ready_node_count"], "a known zero count is published")

	_, encoded = newCaptured(TypeTemplateBuildCompleted, LifecycleFields{})
	require.NotContains(t, decodeBody(t, encoded), "event_data",
		"an unreported count and empty strings must not produce event_data at all")

	_, encoded = newCaptured(TypeTemplateBuildFailed, LifecycleFields{InstanceType: "SA2", BuildMode: "remote:SA2"})
	data, ok = decodeBody(t, encoded)["event_data"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "SA2", data["instance_type"])
	require.Equal(t, "remote:SA2", data["build_mode"])
	require.NotContains(t, data, "source_image_ref", "an empty source_image_ref must be omitted, not \"\"")
	require.NotContains(t, data, "error_message", "an empty error_message must be omitted, not \"\"")
}
