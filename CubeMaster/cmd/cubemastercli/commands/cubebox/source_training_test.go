package cubebox

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urfave/cli"
)

func trainingCLIApp() *cli.App {
	app := cli.NewApp()
	app.Commands = []cli.Command{TemplateCommand, SnapshotCommand, SourceTrainCommand}
	app.Flags = []cli.Flag{cli.StringFlag{Name: "address"}, cli.StringFlag{Name: "port"},
		cli.DurationFlag{Name: "timeout", Value: time.Second}}
	return app
}

func TestCreateImageTrainingWaitsInJSONAndPreservesSourceOnFailure(t *testing.T) {
	for _, status := range []string{"TRAINED", "BUSY", "FAILED"} {
		t.Run(status, func(t *testing.T) {
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.Method+" "+r.URL.Path)
				switch r.URL.Path {
				case "/cube/template/from-image":
					state := "BUILDING"
					if r.Method == http.MethodGet {
						state = "READY"
					}
					fmt.Fprintf(w, `{"ret":{"ret_code":200},"job":{"job_id":"job-test","template_id":"tpl-test","status":%q}}`, state)
				case "/cube/source-training":
					var body map[string]string
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if body["source_id"] != "tpl-test" || body["kind"] != "template" {
						t.Errorf("training body=%v", body)
					}
					fmt.Fprintf(w, `{"ret":{"ret_code":200},"training":{"status":%q,"source_id":"tpl-test","training_dir":"/training/test","manifest_path":"/training/test/training-manifest.json"}}`, status)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
				}
			}))
			defer server.Close()
			host, port := splitHostPort(t, server.URL)
			var runErr error
			output := captureStdout(t, func() {
				runErr = trainingCLIApp().Run([]string{"test", "--address", host, "--port", port,
					"template", "create-from-image", "--image", "image", "--writable-layer-size", "1Gi", "--train", "--json", "--interval", "1ns"})
			})
			if runErr != nil {
				t.Fatal(runErr)
			}
			if strings.Join(requests, ",") != "POST /cube/template/from-image,GET /cube/template/from-image,POST /cube/source-training" {
				t.Fatalf("requests=%v", requests)
			}
			var result templateImageJobResponse
			if err := json.Unmarshal([]byte(output), &result); err != nil {
				t.Fatalf("output=%q err=%v", output, err)
			}
			if result.Job.TemplateID != "tpl-test" || result.Training == nil || result.Training.Status != status {
				t.Fatalf("result=%+v", result)
			}
			if status != "TRAINED" && result.Training.Warning == "" {
				t.Fatal("missing training warning")
			}
		})
	}
}

func TestCreateImageTrainingDisabledByDefault(t *testing.T) {
	count := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count++
		if r.URL.Path != "/cube/template/from-image" || r.Method != http.MethodPost {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		fmt.Fprint(w, `{"ret":{"ret_code":200},"job":{"job_id":"job-test","template_id":"tpl-test","status":"BUILDING"}}`)
	}))
	defer server.Close()
	host, port := splitHostPort(t, server.URL)
	var err error
	captureStdout(t, func() {
		err = trainingCLIApp().Run([]string{"test", "--address", host, "--port", port, "template", "create-from-image", "--image", "image", "--writable-layer-size", "1Gi", "--json"})
	})
	if err != nil || count != 1 {
		t.Fatalf("err=%v requests=%d", err, count)
	}
}

func TestCreateImageTrainRejectsDetachBeforeRequests(t *testing.T) {
	ctx := newCreateFromImageContext(t, []string{"--image", "image", "--writable-layer-size", "1Gi", "--train", "--detach"})
	err := TemplateCreateFromImageCommand.Action.(func(*cli.Context) error)(ctx)
	if err == nil || !strings.Contains(err.Error(), "--train") {
		t.Fatalf("err=%v", err)
	}
}

func TestTemplateCreateTrainingTransportFailureKeepsSource(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cube/template":
			fmt.Fprint(w, `{"ret":{"ret_code":200},"template_id":"tpl-created","status":"READY"}`)
		case "/cube/source-training":
			http.Error(w, "worker unavailable", http.StatusServiceUnavailable)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	host, port := splitHostPort(t, server.URL)
	file := filepath.Join(t.TempDir(), "request.json")
	if err := os.WriteFile(file, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	var runErr error
	output := captureStdout(t, func() {
		runErr = trainingCLIApp().Run([]string{"test", "--address", host, "--port", port, "template", "create", "--file", file, "--train", "--json"})
	})
	if runErr != nil {
		t.Fatal(runErr)
	}
	var result templateResponse
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatal(err)
	}
	if result.TemplateID != "tpl-created" || result.Training == nil || result.Training.Status != "FAILED" || result.Training.Warning == "" {
		t.Fatalf("result=%+v", result)
	}
}

func TestTemplateTrainingReadinessKeepsLastKnownState(t *testing.T) {
	file := filepath.Join(t.TempDir(), "request.json")
	if err := os.WriteFile(file, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		args   []string
		source string
	}{
		{"template", []string{"create", "--file", file}, `"template_id":"tpl-created","job_id":"job-created","status":%q`},
		{"image", []string{"create-from-image", "--image", "image", "--writable-layer-size", "1Gi"}, `"job":{"job_id":"job-created","template_id":"tpl-created","status":%q}`},
	} {
		for _, outcome := range []string{"poll unavailable", "creation failed"} {
			t.Run(tc.name+"/"+outcome, func(t *testing.T) {
				var methods []string
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					methods = append(methods, r.Method)
					status := "PENDING"
					switch len(methods) {
					case 1:
					case 2:
						status = "BUILDING"
					case 3:
						if outcome == "poll unavailable" {
							http.Error(w, "temporary", http.StatusServiceUnavailable)
							return
						}
						status = "FAILED"
					default:
						t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
						http.Error(w, "unexpected", http.StatusInternalServerError)
						return
					}
					fmt.Fprintf(w, `{"ret":{"ret_code":200},`+tc.source+"}", status)
				}))
				defer server.Close()
				host, port := splitHostPort(t, server.URL)
				args := append([]string{"test", "--address", host, "--port", port, "template"}, tc.args...)
				var runErr error
				output := captureStdout(t, func() {
					runErr = trainingCLIApp().Run(append(args, "--train", "--json", "--interval", "1ns"))
				})
				var result struct {
					templateResponse
					Job *struct {
						TemplateID string `json:"template_id"`
						JobID      string `json:"job_id"`
						Status     string `json:"status"`
					} `json:"job"`
				}
				if err := json.Unmarshal([]byte(output), &result); err != nil {
					t.Fatalf("output=%q: %v", output, err)
				}
				id, job, status := result.TemplateID, result.JobID, result.Status
				if result.Job != nil {
					id, job, status = result.Job.TemplateID, result.Job.JobID, result.Job.Status
				}
				if id != "tpl-created" || job != "job-created" || strings.Join(methods, ",") != "POST,GET,GET" {
					t.Fatalf("source=%q job=%q requests=%v", id, job, methods)
				}
				if outcome == "poll unavailable" {
					if runErr != nil || status != "BUILDING" || result.Training == nil || result.Training.Status != "FAILED" || result.Training.SourceID != id || !strings.Contains(result.Training.Warning, "503") {
						t.Fatalf("run error=%v output=%s", runErr, output)
					}
				} else if runErr == nil || status != "FAILED" {
					t.Fatalf("run error=%v output=%s", runErr, output)
				}
			})
		}
	}
}

func TestExistingSourceTrainExplicitRetryWithoutCreation(t *testing.T) {
	for _, status := range []string{"TRAINED", "BUSY", "FAILED"} {
		t.Run(status, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.URL.Path != "/cube/source-training" || r.Method != http.MethodPost {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				var request map[string]interface{}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
				}
				if request["source_id"] != "tpl-team-prod" || request["kind"] != "template" || request["retry"] != true {
					t.Errorf("request=%v", request)
				}
				fmt.Fprintf(w, `{"ret":{"ret_code":200},"training":{"status":%q,"source_id":"tpl-team-prod","training_dir":"/training/test","manifest_path":"/training/test/training-manifest.json"}}`, status)
			}))
			defer server.Close()
			host, port := splitHostPort(t, server.URL)
			var runErr error
			output := captureStdout(t, func() {
				runErr = trainingCLIApp().Run([]string{"test", "--address", host, "--port", port, "train", "--source-id", "tpl-team-prod", "--retry", "--json"})
			})
			var result sourceTrainingResponse
			if err := json.Unmarshal([]byte(output), &result); err != nil {
				t.Fatal(err)
			}
			if result.Training == nil || result.Training.Status != status || calls != 1 {
				t.Fatalf("result=%+v calls=%d", result, calls)
			}
			if status == "TRAINED" && runErr != nil {
				t.Fatal(runErr)
			}
			if status != "TRAINED" && (runErr == nil || result.Training.Warning != "training is unavailable: "+status) {
				t.Fatalf("expected explicit failure and warning: %+v err=%v", result, runErr)
			}
		})
	}
}

type trainingRoundTripper func(*http.Request) (*http.Response, error)

func (f trainingRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTrainingRequestHasDedicatedCleanupAwareTimeout(t *testing.T) {
	original := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = original })
	http.DefaultClient = &http.Client{Transport: trainingRoundTripper(func(r *http.Request) (*http.Response, error) {
		deadline, ok := r.Context().Deadline()
		if !ok || time.Until(deadline) < 22*time.Minute || time.Until(deadline) > 23*time.Minute {
			t.Errorf("training deadline=%v, exists=%t", deadline, ok)
		}
		if r.Header.Get("Content-Type") != "application/json" {
			t.Error("missing JSON content type")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ret":{"ret_code":200}}`)), Header: make(http.Header)}, nil
	})}
	c := newDestroyContext(t, []string{"--address", "127.0.0.1", "--port", "8089", "--timeout", "1s"}, nil)
	if err := doSourceTrainingRequest(c, "req", []byte(`{}`), &sourceTrainingResponse{}); err != nil {
		t.Fatal(err)
	}
	if c.GlobalDuration("timeout") != time.Second {
		t.Fatal("ordinary command timeout was changed")
	}
}

func TestSnapshotTrainWaitsForOperationBeforeTraining(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.Path)
		switch r.URL.Path {
		case "/cube/snapshot":
			fmt.Fprint(w, `{"ret":{"ret_code":200},"snapshot":{"snapshot_id":"snap-test"},"operation":{"operation_id":"op-test","status":"RUNNING"}}`)
		case "/cube/operation/op-test":
			fmt.Fprint(w, `{"ret":{"ret_code":200},"operation":{"operation_id":"op-test","status":"READY"}}`)
		case "/cube/snapshot/snap-test":
			fmt.Fprint(w, `{"ret":{"ret_code":200},"snapshot":{"snapshot_id":"snap-test","status":"READY"}}`)
		case "/cube/source-training":
			fmt.Fprint(w, `{"ret":{"ret_code":200},"training":{"status":"REUSED","source_id":"snap-test","training_dir":"/training/test","manifest_path":"/training/test/training-manifest.json"}}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	host, port := splitHostPort(t, server.URL)
	var err error
	output := captureStdout(t, func() {
		err = trainingCLIApp().Run([]string{"test", "--address", host, "--port", port, "snapshot", "create", "--sandbox-id", "sandbox-test", "--train", "--json", "--interval", "1ns"})
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(requests, ",") != "/cube/snapshot,/cube/operation/op-test,/cube/snapshot/snap-test,/cube/source-training" {
		t.Fatalf("requests=%v", requests)
	}
	var result snapshotResponse
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatal(err)
	}
	if result.Training == nil || result.Training.Status != "REUSED" {
		t.Fatalf("result=%+v", result)
	}
}

func TestSnapshotCreationDoesNotTrainByDefault(t *testing.T) {
	count := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count++
		if r.URL.Path != "/cube/snapshot" || r.Method != http.MethodPost {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		fmt.Fprint(w, `{"ret":{"ret_code":200},"snapshot":{"snapshot_id":"snap-created","status":"CREATING"}}`)
	}))
	defer server.Close()
	host, port := splitHostPort(t, server.URL)
	var runErr error
	output := captureStdout(t, func() {
		runErr = trainingCLIApp().Run([]string{"test", "--address", host, "--port", port, "snapshot", "create", "--sandbox-id", "sandbox", "--json"})
	})
	if runErr != nil || count != 1 {
		t.Fatalf("err=%v requests=%d", runErr, count)
	}
	if strings.Contains(output, `"training"`) {
		t.Fatalf("unexpected training field: %s", output)
	}
}

func TestSnapshotTrainingReadinessKeepsSnapshotAndOperation(t *testing.T) {
	for _, target := range []string{"operation", "snapshot"} {
		for _, outcome := range []string{"poll unavailable", "creation failed"} {
			t.Run(target+"/"+outcome, func(t *testing.T) {
				var methods []string
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					methods = append(methods, r.Method)
					switch r.URL.Path {
					case "/cube/snapshot":
						operationStatus := "RUNNING"
						if target == "snapshot" {
							operationStatus = "READY"
						}
						fmt.Fprintf(w, `{"ret":{"ret_code":200},"snapshot":{"snapshot_id":"snap-test","status":"CREATING"},"operation":{"operation_id":"op-test","status":%q}}`, operationStatus)
					case "/cube/operation/op-test", "/cube/snapshot/snap-test":
						if outcome == "poll unavailable" {
							http.Error(w, "temporary", http.StatusServiceUnavailable)
							return
						}
						fmt.Fprint(w, `{"ret":{"ret_code":200},"snapshot":{"snapshot_id":"snap-test","status":"FAILED","last_error":"cannot capture"},"operation":{"operation_id":"op-test","status":"FAILED","error_message":"cannot capture"}}`)
					default:
						t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
						http.Error(w, "unexpected", http.StatusInternalServerError)
					}
				}))
				defer server.Close()
				host, port := splitHostPort(t, server.URL)
				var runErr error
				output := captureStdout(t, func() {
					runErr = trainingCLIApp().Run([]string{"test", "--address", host, "--port", port, "snapshot", "create", "--sandbox-id", "sandbox", "--train", "--json", "--interval", "1ns"})
				})
				var result snapshotResponse
				if err := json.Unmarshal([]byte(output), &result); err != nil {
					t.Fatal(err)
				}
				if strings.Join(methods, ",") != "POST,GET" || result.Snapshot == nil || result.Snapshot.SnapshotID != "snap-test" || result.Operation == nil || result.Operation.OperationID != "op-test" {
					t.Fatalf("requests=%v output=%s", methods, output)
				}
				if outcome == "poll unavailable" {
					if runErr != nil || result.Snapshot.Status != "CREATING" || result.Training == nil || result.Training.Status != "FAILED" || result.Training.SourceID != "snap-test" || !strings.Contains(result.Training.Warning, "503") {
						t.Fatalf("run error=%v output=%s", runErr, output)
					}
				} else if runErr == nil || !strings.Contains(runErr.Error(), "cannot capture") || (result.Snapshot.Status != "FAILED" && result.Operation.Status != "FAILED") {
					t.Fatalf("run error=%v output=%s", runErr, output)
				}
			})
		}
	}
}
