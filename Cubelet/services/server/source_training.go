// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/tencentcloud/CubeSandbox/pkgs/proto/sourcetraining"
)

type sourceTrainingConfig struct {
	Python         string   `json:"python"`
	Script         string   `json:"script"`
	CubeBench      string   `json:"cube_bench"`
	RuntimeBinary  []string `json:"runtime_binary"`
	RuntimeSHA256  string   `json:"runtime_sha256"`
	ExpectedKernel string   `json:"expected_kernel"`
	RegistryRoot   string   `json:"registry_root"`
	VolumesRoot    string   `json:"volumes_root"`
	MasterIP       string   `json:"master_ip"`
	MasterPort     int      `json:"master_port"`
}

func sourceTrainingHandler(w http.ResponseWriter, r *http.Request) {
	token := os.Getenv("CUBE_SOURCE_TRAINING_TOKEN")
	if token == "" {
		http.Error(w, "source training is disabled", http.StatusServiceUnavailable)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	req := sourcetraining.NodeRequest{}
	if r.Method == http.MethodGet {
		req.SourceID = r.URL.Query().Get("source_id")
		req.Kind = r.URL.Query().Get("kind")
	} else {
		decoder := json.NewDecoder(io.LimitReader(r.Body, 4096))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&req) != nil || net.ParseIP(req.NodeIP) == nil {
			http.Error(w, "invalid source training request", http.StatusBadRequest)
			return
		}
	}
	if !sourcetraining.ValidSource(req.SourceID) {
		http.Error(w, "invalid source ID", http.StatusBadRequest)
		return
	}
	kind := "template"
	if strings.HasPrefix(req.SourceID, "snap-") {
		kind = "snapshot"
	}
	if req.Kind != "" && req.Kind != kind {
		http.Error(w, "source kind differs", http.StatusBadRequest)
		return
	}
	req.Kind = kind
	result := executeSourceTraining(r.Context(), r.Method, req)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

func executeSourceTraining(ctx context.Context, method string, req sourcetraining.NodeRequest) sourcetraining.Result {
	path := os.Getenv("CUBE_SOURCE_TRAINING_CONFIG")
	if path == "" {
		path = "/etc/cube/source-training.json"
	}
	cfg := sourceTrainingConfig{}
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0022 != 0 {
		return sourcetraining.Failed(req.SourceID, "source training worker configuration unavailable or writable by others")
	}
	if owner, ok := st.Sys().(*syscall.Stat_t); !ok || owner.Uid != uint32(os.Geteuid()) {
		return sourcetraining.Failed(req.SourceID, "training configuration must belong to the service user")
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &cfg) != nil {
		return sourcetraining.Failed(req.SourceID, "invalid source training worker configuration")
	}
	if cfg.Python == "" {
		cfg.Python = "/usr/bin/python3"
	}
	if cfg.RegistryRoot == "" {
		cfg.RegistryRoot = "/data/cube-training"
	}
	if cfg.VolumesRoot == "" {
		cfg.VolumesRoot = "/data/cubelet/storage/xfs/objects/volumes"
	}
	for _, p := range append([]string{cfg.Python, cfg.Script, cfg.CubeBench, cfg.RegistryRoot, cfg.VolumesRoot}, cfg.RuntimeBinary...) {
		if !filepath.IsAbs(p) {
			return sourcetraining.Failed(req.SourceID, "training worker paths must be absolute")
		}
	}
	if len(cfg.RuntimeBinary) == 0 || len(cfg.RuntimeSHA256) != 64 || cfg.ExpectedKernel == "" {
		return sourcetraining.Failed(req.SourceID, "training runtime identity is not configured")
	}
	section := "3.2"
	if req.Kind == "snapshot" {
		section = "4.3"
	}
	args := []string{cfg.Script, "discover", "--source-id", req.SourceID, "--section", section, "--registry-root", cfg.RegistryRoot, "--runtime-sha256", cfg.RuntimeSHA256}
	if method == http.MethodPost {
		args = []string{cfg.Script, "train", "--kind", req.Kind, "--source-id", req.SourceID, "--registry-root", cfg.RegistryRoot, "--volumes-root", cfg.VolumesRoot, "--runtime-sha256", cfg.RuntimeSHA256, "--expected-kernel", cfg.ExpectedKernel, "--cube-bench", cfg.CubeBench}
		if cfg.MasterIP == "" || cfg.MasterPort < 1 || cfg.MasterPort > 65535 {
			return sourcetraining.Failed(req.SourceID, "training master endpoint is not configured")
		}
		args = append(args, "--master-ip", cfg.MasterIP, "--master-port", fmt.Sprint(cfg.MasterPort), "--training-node-ip", req.NodeIP)
		if req.Retry {
			args = append(args, "--retry")
		}
		if req.TemplateID != "" {
			args = append(args, "--template-id", req.TemplateID)
		}
		for _, binary := range cfg.RuntimeBinary {
			args = append(args, "--runtime-binary", binary)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, cfg.Python, args...)
	command.Cancel = func() error {
		if command.Process == nil {
			return nil
		}
		return command.Process.Signal(syscall.SIGTERM)
	}
	command.WaitDelay = 6 * time.Minute
	output, err := command.Output()
	if err != nil {
		return sourcetraining.Failed(req.SourceID, "training worker failed; source is retained")
	}
	result := sourcetraining.Result{}
	if len(output) > 1024*1024 || json.Unmarshal(output, &result) != nil || result.SourceID != req.SourceID {
		return sourcetraining.Failed(req.SourceID, "invalid training worker result")
	}
	switch result.Status {
	case "TRAINED", "REUSED", "BUSY", "FAILED":
	default:
		return sourcetraining.Failed(req.SourceID, fmt.Sprintf("unknown training worker status %q", result.Status))
	}
	if (result.Status == "TRAINED" || result.Status == "REUSED") && (result.TrainingDir == "" || result.ManifestPath == "") {
		return sourcetraining.Failed(req.SourceID, "training result has no validated artifact reference")
	}
	return result
}
