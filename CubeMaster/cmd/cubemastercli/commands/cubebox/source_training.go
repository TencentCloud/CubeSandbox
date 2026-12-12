// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	jsoniter "github.com/json-iterator/go"
	commands "github.com/tencentcloud/CubeSandbox/CubeMaster/cmd/cubemastercli/commands"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/sourcetraining"
	"github.com/urfave/cli"
)

// Training is optional post-creation work. Its failure must not lose the source
// ID or turn a successfully created source into a failed creation.
type sourceTrainingResult struct {
	Status       string `json:"status"`
	SourceID     string `json:"source_id"`
	TrainingDir  string `json:"training_dir,omitempty"`
	ManifestPath string `json:"manifest_path,omitempty"`
	Warning      string `json:"warning,omitempty"`
}

type sourceTrainingResponse struct {
	Ret      *types.Ret            `json:"ret,omitempty"`
	Training *sourceTrainingResult `json:"training,omitempty"`
}

var SourceTrainCommand = cli.Command{
	Name:  "train",
	Usage: "train an existing template or runtime snapshot without recreating it",
	Flags: []cli.Flag{
		cli.StringFlag{Name: "source-id", Usage: "existing tpl-* or snap-* source ID"},
		cli.BoolFlag{Name: "retry", Usage: "explicitly retry a failed or interrupted training task"},
		cli.BoolFlag{Name: "json", Usage: "print training status and artifact references as JSON"},
	},
	Action: func(c *cli.Context) error {
		id := strings.TrimSpace(c.String("source-id"))
		if !sourcetraining.ValidSource(id) {
			return errors.New("source-id must identify an existing tpl-* or snap-* source")
		}
		kind := "template"
		if strings.HasPrefix(id, "snap-") {
			kind = "snapshot"
		}
		result := requestSourceTraining(c, id, kind)
		if c.Bool("json") {
			commands.PrintAsJSON(&sourceTrainingResponse{Training: result})
		} else {
			printSourceTraining(result)
		}
		if result.Status != "TRAINED" && result.Status != "REUSED" {
			return errors.New(result.Warning)
		}
		return nil
	},
}

func requestSourceTraining(c *cli.Context, sourceID, kind string) *sourceTrainingResult {
	result := &sourceTrainingResult{Status: "FAILED", SourceID: sourceID}
	if sourceID == "" {
		result.Warning = "training requires a source ID"
		return result
	}
	requestID := uuid.NewString()
	request := map[string]interface{}{
		"request_id": requestID, "source_id": sourceID, "kind": kind,
	}
	if c.Bool("retry") {
		request["retry"] = true
	}
	body, err := jsoniter.Marshal(request)
	if err != nil {
		result.Warning = err.Error()
		return result
	}
	rsp := &sourceTrainingResponse{}
	if err = doSourceTrainingRequest(c, requestID, body, rsp); err != nil {
		result.Warning = "training request failed: " + err.Error()
		return result
	}
	if err = ensureSuccessRet(rsp.Ret); err != nil {
		result.Warning = "training failed: " + err.Error()
		return result
	}
	if rsp.Training == nil || rsp.Training.SourceID != sourceID {
		result.Warning = "training returned no matching result"
		return result
	}
	result = rsp.Training
	switch result.Status {
	case "TRAINED", "REUSED":
		if result.ManifestPath == "" || result.TrainingDir == "" {
			result.Status, result.Warning = "FAILED", "training returned no validated artifact reference"
		}
	case "BUSY", "FAILED":
		if result.Warning == "" {
			result.Warning = "training is unavailable: " + result.Status
		}
	default:
		result.Warning = "training did not return a terminal result: " + result.Status
		result.Status = "FAILED"
	}
	return result
}

func doSourceTrainingRequest(c *cli.Context, requestID string, body []byte, result *sourceTrainingResponse) error {
	servers := getServerAddrs(c)
	if len(servers) == 0 || strings.TrimSpace(servers[0]) == "" {
		return errors.New("no server addr")
	}
	// Keep the ordinary creation timeout unchanged. Training includes capture,
	// decode and owned-resource cleanup; the Master proxy may take 22 minutes.
	timeout := 23 * time.Minute
	if c.GlobalDuration("timeout") > timeout {
		timeout = c.GlobalDuration("timeout")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	endpoint := fmt.Sprintf("http://%s/cube/source-training", net.JoinHostPort(servers[0], c.GlobalString("port")))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set(constants.Caller, "mastercli")
	req.Header.Set("Content-Type", "application/json")
	if callerHostIP := c.String("callerhostip"); callerHostIP != "" {
		req.Header.Set(constants.CallerHostIP, callerHostIP)
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("training HTTP status %d", response.StatusCode)
	}
	return getBodyData(response, result)
}

func printSourceTraining(result *sourceTrainingResult) {
	if result == nil {
		return
	}
	log.Printf("training_status: %s source_id: %s\n", result.Status, result.SourceID)
	if result.ManifestPath != "" {
		log.Printf("training_manifest: %s\n", result.ManifestPath)
	}
	if result.Warning != "" {
		log.Printf("WARNING: %s\n", result.Warning)
	}
}

// The source was accepted. If polling fails, report the last confirmed
// creation state and explain why training did not run.
func trainingReadinessWarning(sourceID string, err error) *sourceTrainingResult {
	return &sourceTrainingResult{Status: "FAILED", SourceID: sourceID,
		Warning: "could not confirm source readiness; training was not started: " + err.Error()}
}

func trainImageSource(c *cli.Context, rsp *templateImageJobResponse) (*sourceTrainingResult, error) {
	if rsp.Job == nil || rsp.Job.JobID == "" {
		return nil, errors.New("template creation returned no job to await before training")
	}
	for !strings.EqualFold(rsp.Job.Status, "READY") {
		if strings.EqualFold(rsp.Job.Status, "FAILED") {
			return nil, errors.New(imageJobFailureMessage(rsp.Job))
		}
		time.Sleep(watchInterval(c))
		current, err := fetchTemplateImageJob(c, rsp.Job.JobID)
		if err != nil {
			return trainingReadinessWarning(rsp.Job.TemplateID, err), nil
		}
		if current.Job == nil || current.Job.JobID != rsp.Job.JobID || current.Job.Status == "" ||
			(rsp.Job.TemplateID != "" && current.Job.TemplateID != "" && current.Job.TemplateID != rsp.Job.TemplateID) {
			return trainingReadinessWarning(rsp.Job.TemplateID, errors.New("status response has no matching image job")), nil
		}
		if current.Job.TemplateID == "" {
			current.Job.TemplateID = rsp.Job.TemplateID
		}
		rsp.Job = current.Job
	}
	return requestSourceTraining(c, rsp.Job.TemplateID, "template"), nil
}

func trainTemplateSource(c *cli.Context, rsp *templateResponse) (*sourceTrainingResult, error) {
	if rsp.TemplateID == "" {
		return nil, errors.New("template creation returned no source ID")
	}
	for !strings.EqualFold(rsp.Status, "READY") {
		if strings.EqualFold(rsp.Status, "FAILED") {
			return nil, fmt.Errorf("template creation failed: %s", rsp.LastError)
		}
		time.Sleep(watchInterval(c))
		var current templateResponse
		err := doSnapshotReq(c, http.MethodGet, "/cube/template/"+url.PathEscape(rsp.TemplateID), uuid.NewString(), nil, &current)
		if err == nil {
			err = ensureSuccessRet(current.Ret)
		}
		if err != nil {
			return trainingReadinessWarning(rsp.TemplateID, err), nil
		}
		if current.TemplateID != rsp.TemplateID || current.Status == "" {
			return trainingReadinessWarning(rsp.TemplateID, errors.New("status response has no matching template")), nil
		}
		if current.JobID == "" {
			current.JobID = rsp.JobID
		}
		current.RequestID = rsp.RequestID
		*rsp = current
	}
	return requestSourceTraining(c, rsp.TemplateID, "template"), nil
}

func trainSnapshotSource(c *cli.Context, rsp *snapshotResponse) (*sourceTrainingResult, error) {
	var sourceID string
	if rsp.Snapshot != nil {
		sourceID = rsp.Snapshot.SnapshotID
	}
	if rsp.Operation != nil && sourceID == "" {
		sourceID = rsp.Operation.SnapshotID
	}
	for rsp.Operation != nil && !operationFinished(rsp.Operation) {
		time.Sleep(watchInterval(c))
		current, err := fetchOperationStatus(c, rsp.Operation.OperationID)
		if err != nil {
			return trainingReadinessWarning(sourceID, err), nil
		}
		if current.Operation == nil || current.Operation.OperationID != rsp.Operation.OperationID || current.Operation.Status == "" ||
			(sourceID != "" && current.Operation.SnapshotID != "" && current.Operation.SnapshotID != sourceID) {
			return trainingReadinessWarning(sourceID, errors.New("status response has no matching snapshot operation")), nil
		}
		if current.Operation.SnapshotID == "" {
			current.Operation.SnapshotID = rsp.Operation.SnapshotID
		} else if sourceID == "" {
			sourceID = current.Operation.SnapshotID
		}
		rsp.Operation = current.Operation
	}
	if rsp.Operation != nil && rsp.Operation.Status == "FAILED" {
		return nil, fmt.Errorf("snapshot creation failed: %s", rsp.Operation.ErrorMessage)
	}
	if sourceID == "" {
		return nil, errors.New("snapshot creation returned no source ID")
	}
	for rsp.Snapshot == nil || !strings.EqualFold(rsp.Snapshot.Status, "READY") {
		if rsp.Snapshot != nil && strings.EqualFold(rsp.Snapshot.Status, "FAILED") {
			return nil, fmt.Errorf("snapshot creation failed: %s", rsp.Snapshot.LastError)
		}
		time.Sleep(watchInterval(c))
		var current snapshotResponse
		err := doSnapshotReq(c, http.MethodGet, "/cube/snapshot/"+url.PathEscape(sourceID), uuid.NewString(), nil, &current)
		if err == nil {
			err = ensureSuccessRet(current.Ret)
		}
		if err != nil {
			return trainingReadinessWarning(sourceID, err), nil
		}
		if current.Snapshot == nil || current.Snapshot.SnapshotID != sourceID || current.Snapshot.Status == "" {
			return trainingReadinessWarning(sourceID, errors.New("status response has no matching snapshot")), nil
		}
		rsp.Snapshot = current.Snapshot
	}
	return requestSourceTraining(c, sourceID, "snapshot"), nil
}
