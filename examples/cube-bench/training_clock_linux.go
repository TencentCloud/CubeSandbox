package main

import "golang.org/x/sys/unix"

const trainingWindowProtocol = "create-return-monotonic-v1"

// Match perf record --clockid mono, including when the client and perf are separate processes.
func trainingMonotonicNS() int64 {
	var ts unix.Timespec
	if unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts) != nil {
		// Leave the row unmarked. The collector rejects incomplete samples after cleanup.
		return 0
	}
	return ts.Nano()
}
