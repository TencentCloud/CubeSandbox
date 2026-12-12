//go:build !linux

package main

// The Linux collector clock is unavailable; ownership journaling still works.
const trainingWindowProtocol = ""

func trainingMonotonicNS() int64 { return 0 }
