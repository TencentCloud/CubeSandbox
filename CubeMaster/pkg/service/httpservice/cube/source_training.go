// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package cube

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/common"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/sourcetraining"
)

var resolveTrainingSource = templatecenter.ResolveSourceTraining
var sourceTrainingHTTPClient = &http.Client{Timeout: 22 * time.Minute}

type sourceTrainingResponse struct {
	*types.Res
	Training sourcetraining.Result `json:"training"`
}

func handleSourceTraining(c *gin.Context) {
	// A training command waits through collection and bounded owned-resource cleanup.
	_ = http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(23 * time.Minute))
	req := sourcetraining.Request{}
	if c.Request.Method == http.MethodGet {
		req.SourceID = c.Query("source_id")
	} else if err := json.NewDecoder(io.LimitReader(c.Request.Body, 4096)).Decode(&req); err != nil {
		common.WriteAPI(c, &sourceTrainingResponse{Res: &types.Res{Ret: &types.Ret{RetCode: 1, RetMsg: "invalid training request"}}, Training: sourcetraining.Failed(req.SourceID, "invalid training request")})
		return
	}
	result := proxySourceTraining(c.Request.Context(), c.Request.Method, req)
	// Training is optional; a warning must not turn a successfully created source into an error.
	common.WriteAPI(c, &sourceTrainingResponse{Res: &types.Res{Ret: &types.Ret{RetCode: http.StatusOK, RetMsg: "success"}}, Training: result})
}

func proxySourceTraining(ctx context.Context, method string, req sourcetraining.Request) sourcetraining.Result {
	token := os.Getenv("CUBE_SOURCE_TRAINING_TOKEN")
	port, err := strconv.Atoi(os.Getenv("CUBE_SOURCE_TRAINING_NODE_PORT"))
	if token == "" || err != nil || port < 1 || port > 65535 {
		return sourcetraining.Failed(req.SourceID, "node training transport is not configured")
	}
	resolved, nodeIP, err := resolveTrainingSource(ctx, req, method == http.MethodPost)
	if err != nil {
		return sourcetraining.Failed(req.SourceID, err.Error())
	}
	endpoint := "http://" + net.JoinHostPort(nodeIP, strconv.Itoa(port)) + sourcetraining.NodePath
	payload, _ := json.Marshal(sourcetraining.NodeRequest{Request: resolved, NodeIP: nodeIP})
	if method == http.MethodGet {
		endpoint += "?source_id=" + url.QueryEscape(resolved.SourceID) + "&kind=" + resolved.Kind
	}
	request, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(payload))
	if err != nil {
		return sourcetraining.Failed(req.SourceID, err.Error())
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	response, err := sourceTrainingHTTPClient.Do(request)
	if err != nil {
		return sourcetraining.Failed(req.SourceID, "node training request failed")
	}
	defer response.Body.Close()
	result := sourcetraining.Result{}
	if response.StatusCode != http.StatusOK {
		return sourcetraining.Failed(req.SourceID, fmt.Sprintf("node training returned HTTP %d", response.StatusCode))
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1024*1024)).Decode(&result); err != nil {
		return sourcetraining.Failed(req.SourceID, "invalid node training response")
	}
	if result.SourceID != req.SourceID {
		return sourcetraining.Failed(req.SourceID, "node training source differs")
	}
	switch result.Status {
	case "TRAINED", "REUSED", "BUSY", "FAILED":
	default:
		return sourcetraining.Failed(req.SourceID, "invalid node training status")
	}
	if (result.Status == "TRAINED" || result.Status == "REUSED") && (result.TrainingDir == "" || result.ManifestPath == "") {
		return sourcetraining.Failed(req.SourceID, "training result has no validated artifact reference")
	}
	return result
}
