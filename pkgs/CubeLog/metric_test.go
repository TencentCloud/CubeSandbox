// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package CubeLog

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"
)

func TestTraceUsesInfoAndBypassesLevelFilter(t *testing.T) {
	prevLevel := GetLevel()
	prevMetric := enableLogMetric
	prevWriter := traceStd.writer
	t.Cleanup(func() {
		SetLevel(prevLevel)
		enableLogMetric = prevMetric
		SetTraceOutput(prevWriter)
	})

	SetLevel(ERROR)
	EnableLogMetric()
	var out bytes.Buffer
	SetTraceOutput(&out)

	Trace(&RequestTrace{
		RequestID:      "req-trace-level",
		Action:         "GET",
		CalleeAction:   "/api/v1/anything",
		CalleeEndpoint: "example.test",
		RetCode:        200,
		Cost:           time.Millisecond,
	})

	if out.Len() == 0 {
		t.Fatal("Trace() was filtered by the configured log level")
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(out.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal trace JSON: %v\nraw: %s", err, out.String())
	}
	if payload["LogLevel"] != "INFO" {
		t.Fatalf("trace LogLevel = %#v, want INFO", payload["LogLevel"])
	}
	if payload["RetCode"] != float64(200) {
		t.Fatalf("trace RetCode = %#v, want 200", payload["RetCode"])
	}
}
