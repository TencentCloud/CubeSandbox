// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	pb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestEnvdConcurrentLifecycleStress(t *testing.T) {
	if testing.Short() || os.Getenv("CUBE_ENVD_STRESS") != "1" {
		t.Skip("set CUBE_ENVD_STRESS=1 to run concurrent HTTP stress")
	}
	var calls, failed atomic.Int64
	l := envdTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body struct {
			EnvVars map[string]string `json:"envVars"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			w.WriteHeader(400)
			return
		}
		i, _ := strconv.Atoi(body.EnvVars["CASE"])
		select {
		case <-time.After(time.Duration(i%4) * 100 * time.Millisecond):
			w.WriteHeader(204)
		case <-r.Context().Done():
		}
	})
	jobs := make(chan int)
	var workers sync.WaitGroup
	for w := 0; w < 32; w++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for i := range jobs {
				raw, _ := json.Marshal(map[string]string{"SSL_CERT_FILE": "/bundle", "CASE": strconv.Itoa(i)})
				req := &pb.RunCubeSandboxRequest{InstanceType: "cubebox", Annotations: map[string]string{
					constants.MasterAnnotationCreateTimeEnvVars:    string(raw),
					constants.MasterAnnotationRuntimeSnapshotID:    "snap-stress",
					constants.MasterAnnotationPauseSnapshotID:      "snap-stress",
					constants.MasterAnnotationComponentEnvdVersion: "0.5.11",
				}}
				flow := &workflow.CreateContext{ReqInfo: req, IsRestart: i%2 == 0, PauseEnvdInitHash: envdEnvironmentHash(string(raw), "")}
				if l.initEnvdForCreate(context.Background(), flow, req, &cubeboxstore.CubeBox{IP: "127.0.0.1"}) != nil {
					failed.Add(1)
				}
			}
		}()
	}
	for i := 0; i < 2000; i++ {
		jobs <- i
	}
	close(jobs)
	workers.Wait()
	require.Zero(t, failed.Load())
	require.EqualValues(t, 1000, calls.Load())
	t.Logf("cases=2000 workers=32 cold_init=1000 memory_resume_without_rpc=1000 failed=%d", failed.Load())
}
