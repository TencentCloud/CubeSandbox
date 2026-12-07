package main

import (
	"fmt"
	"slices"
	"strings"
)

const (
	uploadPolicyLocal  = "local"
	uploadPolicyUpload = "upload"
)

func normalizeBackend(backend string) string {
	backend = strings.ToLower(strings.TrimSpace(backend))
	switch backend {
	case "", "xfs", "cow", "cubecow", "reflink", "xfscow":
		return "xfs"
	case "juicefs":
		return "jfs"
	default:
		return backend
	}
}

func evaluateUploads(inventory []upgradeSandbox, paused []string, policy string, stoppingBackends []string) ([]string, error) {
	var pending []string
	for _, sandbox := range inventory {
		if sandbox.Status != sandboxPaused && sandbox.PauseStatus == "" && sandbox.RemoteStatus == "" {
			continue
		}
		backend := normalizeBackend(sandbox.Backend)
		waitForPolicy := policy == uploadPolicyUpload && (backend != "xfs" || sandbox.RemoteStatus != "")
		if !waitForPolicy && !slices.Contains(stoppingBackends, backend) {
			continue
		}
		current := slices.Contains(paused, sandbox.ID)
		switch {
		case sandbox.PauseStatus == "DELETE_FAILED":
		case sandbox.PauseStatus == "FAILED" || sandbox.RemoteStatus == "failed":
			if current {
				return nil, fmt.Errorf("pause snapshot upload failed for sandbox %s (pause_status=%q, remote_status=%q)", sandbox.ID, sandbox.PauseStatus, sandbox.RemoteStatus)
			}
		case sandbox.RemoteStatus == "ready":
		case sandbox.RemoteStatus == "pending" || sandbox.RemoteStatus == "inprogress" || sandbox.RemoteStatus == "running":
			pending = append(pending, sandbox.ID)
		default:
			if current || sandbox.RemoteStatus != "" {
				return nil, fmt.Errorf("unverifiable pause snapshot upload for sandbox %s (remote_status=%q)", sandbox.ID, sandbox.RemoteStatus)
			}
		}
	}
	slices.Sort(pending)
	return pending, nil
}
