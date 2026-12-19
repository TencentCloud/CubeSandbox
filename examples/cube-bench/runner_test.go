package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRunWarmupCompletesBeforeBenchmark(t *testing.T) {
	requestBody, err := (&Config{NetworkPolicy: networkPolicyNone}).buildCreateRequestBody("tpl-warmup", nil)
	if err != nil {
		t.Fatalf("buildCreateRequestBody returned error: %v", err)
	}

	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"sandboxID":"sb-warmup"}`)
	}))
	defer server.Close()

	cfg := &Config{
		Concurrency:    1,
		Warmup:         3,
		Mode:           "create-only",
		APIURL:         server.URL,
		requestBody:    requestBody,
		requestHeaders: map[string]string{},
	}
	var output bytes.Buffer

	client := RunWarmup(cfg, &output)

	if requests != 3 {
		t.Fatalf("requests=%d, want 3", requests)
	}
	if client == nil {
		t.Fatal("RunWarmup returned a nil client")
	}
	want := "    warmup [1/3] ok\n    warmup [2/3] ok\n    warmup [3/3] ok\n\n"
	if output.String() != want {
		t.Fatalf("output=%q, want %q", output.String(), want)
	}
}

func TestBenchOneSendsHostMountMetadata(t *testing.T) {
	rawHostMount := `[
		{"hostPath":"/tmp/data","mountPath":"/mnt/data","readOnly":false}
	]`
	hostMountValue, err := prepareHostMount(rawHostMount)
	if err != nil {
		t.Fatalf("prepareHostMount returned error: %v", err)
	}
	requestBody, err := (&Config{hostMountValue: hostMountValue, NetworkPolicy: networkPolicyNone}).buildCreateRequestBody("tpl-test", nil)
	if err != nil {
		t.Fatalf("buildCreateRequestBody returned error: %v", err)
	}

	var got map[string]any
	handlerErrCh := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/sandboxes" {
			select {
			case handlerErrCh <- fmt.Errorf("request = %s %s", r.Method, r.URL.Path):
			default:
			}
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		if auth := r.Header.Get("Authorization"); auth != "Bearer test-key" {
			select {
			case handlerErrCh <- fmt.Errorf("Authorization=%q, want Bearer test-key", auth):
			default:
			}
			http.Error(w, "unexpected auth", http.StatusUnauthorized)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			select {
			case handlerErrCh <- fmt.Errorf("decode body: %v", err):
			default:
			}
			http.Error(w, "decode body failed", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"sandboxID":"sb-test-001"}`)
	}))
	defer server.Close()

	cfg := &Config{
		Template:       "tpl-test",
		Mode:           "create-only",
		APIURL:         server.URL,
		APIKey:         "test-key",
		HostMount:      rawHostMount,
		hostMountValue: hostMountValue,
		requestBody:    requestBody,
		requestHeaders: map[string]string{"Authorization": "Bearer test-key"},
	}

	result := benchOne(server.Client(), cfg, 1)
	if result.Err != "" {
		t.Fatalf("benchOne returned error: %s", result.Err)
	}
	if result.SandboxID != "sb-test-001" {
		t.Fatalf("SandboxID=%q", result.SandboxID)
	}
	select {
	case err := <-handlerErrCh:
		t.Fatal(err)
	default:
	}

	metadata, ok := got["metadata"].(map[string]any)
	if !ok {
		t.Fatalf("metadata=%#v, want map[string]any", got["metadata"])
	}
	wantHostMount := `[{"hostPath":"/tmp/data","mountPath":"/mnt/data","readOnly":false}]`
	if got := metadata["host-mount"]; got != wantHostMount {
		t.Fatalf("metadata.host-mount=%#v, want %q", got, wantHostMount)
	}
}

func TestBenchOneDeletePath(t *testing.T) {
	requestBody, err := (&Config{NetworkPolicy: networkPolicyNone}).buildCreateRequestBody("tpl-delete", nil)
	if err != nil {
		t.Fatalf("buildCreateRequestBody returned error: %v", err)
	}

	handlerErrCh := make(chan error, 1)
	deleteCalled := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"sandboxID":"sb-delete-001"}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/sb-delete-001":
			deleteCalled = true
			w.WriteHeader(http.StatusNoContent)
		default:
			select {
			case handlerErrCh <- fmt.Errorf("unexpected request = %s %s", r.Method, r.URL.Path):
			default:
			}
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	cfg := &Config{
		Template:       "tpl-delete",
		Mode:           "create-delete",
		APIURL:         server.URL,
		APIKey:         "test-key",
		requestBody:    requestBody,
		requestHeaders: map[string]string{"Authorization": "Bearer test-key"},
	}

	result := benchOne(server.Client(), cfg, 1)
	if result.Err != "" {
		t.Fatalf("benchOne returned error: %s", result.Err)
	}
	select {
	case err := <-handlerErrCh:
		t.Fatal(err)
	default:
	}
	if !deleteCalled {
		t.Fatal("benchOne did not issue the delete request")
	}
}

// TestRunScheduledEndToEnd drives the scheduled path against a mock CubeAPI:
// requests must arrive in sequence order (concurrency=1), each create body
// must carry the scheduled templateID and timeout=lifetime+60, and each DELETE
// must fire only after the sandbox's lifetime elapsed.
func TestRunScheduledEndToEnd(t *testing.T) {
	type createRec struct {
		body map[string]any
		at   time.Time
	}
	var mu sync.Mutex
	var creates []createRec
	deleteDelay := map[string]time.Duration{}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, "decode body failed", http.StatusBadRequest)
				return
			}
			mu.Lock()
			id := fmt.Sprintf("sb-%d", len(creates))
			creates = append(creates, createRec{body: body, at: time.Now()})
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"sandboxID":%q}`, id)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/sandboxes/"):
			id := strings.TrimPrefix(r.URL.Path, "/sandboxes/")
			mu.Lock()
			var n int
			if _, err := fmt.Sscanf(id, "sb-%d", &n); err == nil && n < len(creates) {
				deleteDelay[id] = time.Since(creates[n].at)
			}
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	cfg := &Config{
		Concurrency:    1,
		Total:          4,
		Mode:           "create-delete",
		APIURL:         server.URL,
		Seed:           99,
		Rate:           0, // asap; concurrency=1 keeps order deterministic
		hasLifetime:    true,
		LifetimeMin:    0.30,
		LifetimeMax:    0.35,
		Scheduled:      true,
		Templates:      []TemplateSpec{{TemplateID: "tpl-a", Weight: 1}, {TemplateID: "tpl-b", Weight: 1}},
		requestHeaders: map[string]string{},
		NetworkPolicy:  networkPolicyNone,
	}
	sched := GenerateSequence(cfg, rand.New(rand.NewSource(cfg.Seed)))

	resultCh := make(chan IterResult, cfg.Total)
	go RunScheduled(cfg, sched, resultCh, server.Client())
	var results []IterResult
	for r := range resultCh {
		results = append(results, r)
	}

	mu.Lock()
	defer mu.Unlock()

	if len(creates) != cfg.Total {
		t.Fatalf("creates = %d, want %d", len(creates), cfg.Total)
	}
	for i, rec := range creates {
		wantTpl := sched[i].TemplateID
		if got := rec.body["templateID"]; got != wantTpl {
			t.Fatalf("create #%d templateID = %v, want %s (order broken?)", i, got, wantTpl)
		}
		wantTimeout := float64(int64(sched[i].Lifetime.Seconds()) + 60)
		if got, ok := rec.body["timeout"]; !ok || got != wantTimeout {
			t.Fatalf("create #%d timeout = %v (ok=%v), want %v", i, got, ok, wantTimeout)
		}
	}
	if len(deleteDelay) != cfg.Total {
		t.Fatalf("deletes = %d, want %d", len(deleteDelay), cfg.Total)
	}
	for i := range sched {
		id := fmt.Sprintf("sb-%d", i)
		if got := deleteDelay[id]; got < time.Duration(float64(sched[i].Lifetime)*0.9) {
			t.Fatalf("delete %s fired after %v, want >= ~lifetime %v", id, got, sched[i].Lifetime)
		}
	}

	if len(results) != cfg.Total {
		t.Fatalf("results = %d, want %d", len(results), cfg.Total)
	}
	for _, r := range results {
		if r.Err != "" {
			t.Fatalf("result #%d error: %s", r.Seq, r.Err)
		}
		wantTpl := sched[r.Seq].TemplateID
		if r.TemplateID != wantTpl {
			t.Fatalf("result #%d TemplateID = %q, want %q", r.Seq, r.TemplateID, wantTpl)
		}
		wantLifeMs := float64(sched[r.Seq].Lifetime.Microseconds()) / 1000.0
		if r.LifetimeMs != wantLifeMs {
			t.Fatalf("result #%d LifetimeMs = %v, want %v", r.Seq, r.LifetimeMs, wantLifeMs)
		}
		if r.SchedDelayMs < -1 {
			t.Fatalf("result #%d SchedDelayMs = %v, want >= ~0", r.Seq, r.SchedDelayMs)
		}
	}
}

// TestRunScheduledDryRunReproducible verifies the dry-run scheduled path uses
// a derived rng: same seed -> identical results, and lifetimes are honored.
func TestRunScheduledDryRunReproducible(t *testing.T) {
	newCfg := func() *Config {
		return &Config{
			Concurrency:    3,
			Total:          12,
			Mode:           "create-delete",
			DryRun:         true,
			DryLatencyMean: 2,
			DryLatencyStd:  1,
			DryErrorRate:   0,
			Seed:           5,
			Rate:           0,
			hasLifetime:    true,
			LifetimeMin:    0.01,
			LifetimeMax:    0.02,
			Scheduled:      true,
			Templates:      []TemplateSpec{{TemplateID: "tpl-dry", Weight: 1}},
		}
	}
	run := func() map[int]IterResult {
		cfg := newCfg()
		sched := GenerateSequence(cfg, rand.New(rand.NewSource(cfg.Seed)))
		resultCh := make(chan IterResult, cfg.Total)
		go RunScheduled(cfg, sched, resultCh, nil)
		results := map[int]IterResult{}
		for r := range resultCh {
			results[r.Seq] = r
		}
		return results
	}

	a := run()
	b := run()
	if len(a) != 12 {
		t.Fatalf("results = %d, want 12", len(a))
	}
	for seq := 0; seq < 12; seq++ {
		ra, okA := a[seq]
		rb, okB := b[seq]
		if !okA || !okB {
			t.Fatalf("seq %d missing (a=%v b=%v)", seq, okA, okB)
		}
		if ra.Err != "" {
			t.Fatalf("unexpected error: %s", ra.Err)
		}
		if ra.CreateMs != rb.CreateMs || ra.DeleteMs != rb.DeleteMs {
			t.Fatalf("seq %d not reproducible: %v/%v vs %v/%v",
				seq, ra.CreateMs, ra.DeleteMs, rb.CreateMs, rb.DeleteMs)
		}
		if ra.TemplateID != "tpl-dry" {
			t.Fatalf("seq %d TemplateID = %q", seq, ra.TemplateID)
		}
		if ra.LifetimeMs < 10 || ra.LifetimeMs > 20 {
			t.Fatalf("seq %d LifetimeMs = %v, want within [10, 20]", seq, ra.LifetimeMs)
		}
	}
}

// TestBenchOneLegacyLeavesScheduledFieldsZero pins legacy behavior: without
// scheduling flags the new IterResult diagnostics stay zero.
func TestBenchOneLegacyLeavesScheduledFieldsZero(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"sandboxID":"sb-legacy"}`)
	}))
	defer server.Close()

	cfg := &Config{
		Mode:           "create-only",
		APIURL:         server.URL,
		requestBody:    []byte(`{"templateID":"tpl-legacy"}`),
		requestHeaders: map[string]string{},
	}
	r := benchOne(server.Client(), cfg, 1)
	if r.Err != "" {
		t.Fatalf("benchOne error: %s", r.Err)
	}
	if r.TemplateID != "" || r.ScheduledArrivalMs != 0 || r.ActualStartMs != 0 || r.SchedDelayMs != 0 || r.LifetimeMs != 0 {
		t.Fatalf("legacy result has scheduled fields set: %+v", r)
	}
}

func TestBenchOneKeepsOwnershipWhenDeleteFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "owned-ids.txt")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			fmt.Fprint(w, `{"sandboxID":"sb-owned"}`)
			return
		}
		journal, err := os.ReadFile(path)
		if err != nil || string(journal) != "sb-owned\n" {
			t.Errorf("journal before DELETE=%q, err=%v", journal, err)
		}
		http.Error(w, "delete failed", http.StatusInternalServerError)
	}))
	defer server.Close()
	result := benchOne(server.Client(), &Config{
		APIURL: server.URL, Mode: "create-delete", OwnedIDsFile: path,
	}, 1)
	if result.SandboxID != "sb-owned" || result.Err == "" {
		t.Fatalf("result=%+v, want ownership retained alongside delete error", result)
	}
}

func TestBenchOneCleansUpAfterJournalError(t *testing.T) {
	for _, tc := range []struct {
		mode         string
		deleteStatus int
	}{
		{"create-only", http.StatusNoContent},
		{"create-delete", http.StatusNoContent},
		{"create-only", http.StatusInternalServerError},
	} {
		t.Run(fmt.Sprintf("%s/%d", tc.mode, tc.deleteStatus), func(t *testing.T) {
			const id = "sb-training_1"
			journal := filepath.Join(t.TempDir(), "owned-ids.txt")
			var calls []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, r.Method+" "+r.URL.RequestURI())
				if r.Method == http.MethodPost {
					fmt.Fprintf(w, `{"sandboxID":%q}`, id)
					return
				}
				if r.Header.Get("Authorization") != "Bearer training" {
					t.Error("cleanup missing authorization")
				}
				w.WriteHeader(tc.deleteStatus)
			}))
			cfg := &Config{
				APIURL: server.URL, Mode: tc.mode, OwnedIDsFile: journal,
				requestHeaders: map[string]string{"Authorization": "Bearer training"},
			}
			result := benchOne(server.Client(), cfg, 1)
			server.Close()
			want := "POST /sandboxes,DELETE /sandboxes/" + id
			if got := strings.Join(calls, ","); got != want {
				t.Fatalf("requests = %q, want %q", got, want)
			}
			if result.SandboxID != id || !strings.Contains(result.Err, "ownership journal") || !strings.Contains(result.Err, id) {
				t.Fatalf("lost journal error or sandbox ID: %+v", result)
			}
			if got := strings.Contains(result.Err, "cleanup failed: delete HTTP 500"); got != (tc.deleteStatus == http.StatusInternalServerError) {
				t.Fatalf("unexpected cleanup status: %q", result.Err)
			}
			if _, err := os.Stat(journal); !os.IsNotExist(err) {
				t.Fatalf("missing journal was recreated: %v", err)
			}
		})
	}
}

func TestTrainingJournalRefusesAppendAfterTornRecord(t *testing.T) {
	t.Setenv("CUBE_TRAINING_OWNED_JOURNAL", "guarded-v1")
	file := filepath.Join(t.TempDir(), "owners")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := journalOwnedID(file, "first"); err != nil {
		t.Fatal(err)
	}
	// This is the exact file state left by a short regular-file append.
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("tor"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	var deleted []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			fmt.Fprint(w, `{"sandboxID":"next"}`)
			return
		}
		deleted = append(deleted, r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	result := benchOne(server.Client(), &Config{APIURL: server.URL, Mode: "create-only", OwnedIDsFile: file}, 2)
	server.Close()
	if !strings.Contains(result.Err, "incomplete previous ownership record") || len(deleted) != 1 || deleted[0] != "/sandboxes/next" {
		t.Fatalf("unexpected recovery: %+v, deletes=%v", result, deleted)
	}
	data, err := os.ReadFile(file)
	if err != nil || string(data) != "# cube-bench guarded-v1\nfirst\ntor" {
		t.Fatalf("journal=%q err=%v", data, err)
	}
}

func TestBenchOneRejectsUnsafeOwnedID(t *testing.T) {
	for _, id := range []string{"", "sb-one\nsb-two", " sb-one", "../another", "sb/another", "sb?x", "sb%2Fanother", "-option"} {
		t.Run(id, func(t *testing.T) {
			journal := filepath.Join(t.TempDir(), "owned-ids.txt")
			if err := os.WriteFile(journal, nil, 0600); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					t.Errorf("unexpected %s %s for invalid ID %q", r.Method, r.URL, id)
				}
				fmt.Fprintf(w, `{"sandboxID":%q}`, id)
			}))
			defer server.Close()
			result := benchOne(server.Client(), &Config{Mode: "create-delete", APIURL: server.URL, OwnedIDsFile: journal}, 1)
			if !strings.Contains(result.Err, "invalid created sandbox ID") {
				t.Fatalf("result = %+v", result)
			}
			if data, err := os.ReadFile(journal); err != nil || len(data) != 0 {
				t.Fatalf("journal = %q, err = %v", data, err)
			}
		})
	}
}

// Record when the transport returns the headers and when body consumption begins.
// A blocking body or journal write must not extend the training selection window.
type trainingResponse struct {
	body                    *strings.Reader
	returnedNS, firstReadNS int64
}

func (r *trainingResponse) RoundTrip(req *http.Request) (*http.Response, error) {
	r.returnedNS = trainingMonotonicNS()
	return &http.Response{StatusCode: http.StatusCreated, Body: r}, nil
}

func (r *trainingResponse) Read(p []byte) (int, error) {
	if r.firstReadNS == 0 {
		r.firstReadNS = trainingMonotonicNS()
	}
	return r.body.Read(p)
}

func (r *trainingResponse) Close() error { return nil }

func TestCreateReturnClockOnlyWithTrainingJournal(t *testing.T) {
	for _, training := range []bool{false, true} {
		t.Run(fmt.Sprintf("training-%t", training), func(t *testing.T) {
			dir := t.TempDir()
			cfg := Config{APIURL: "http://fixture.invalid", Mode: "create-only", Output: filepath.Join(dir, "report.json")}
			if training {
				cfg.OwnedIDsFile = filepath.Join(dir, "owners")
				if err := os.WriteFile(cfg.OwnedIDsFile, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			transport := &trainingResponse{body: strings.NewReader(`{"sandboxID":"vm-fixture"}`)}
			res := benchOne(&http.Client{Transport: transport}, &cfg, 1)
			if res.Err != "" || res.SandboxID != "vm-fixture" {
				t.Fatalf("create result: %+v", res)
			}
			enabled := training && trainingWindowProtocol != ""
			if enabled {
				if res.CreateReturnMonoNS <= 0 || res.CreateReturnMonoNS < transport.returnedNS || res.CreateReturnMonoNS > transport.firstReadNS {
					t.Fatalf("return marker %d outside header/body boundary [%d,%d]", res.CreateReturnMonoNS, transport.returnedNS, transport.firstReadNS)
				}
			} else if res.CreateReturnMonoNS != 0 {
				t.Fatal("unexpected training clock")
			}
			if training {
				data, err := os.ReadFile(cfg.OwnedIDsFile)
				if err != nil || string(data) != "vm-fixture\n" {
					t.Fatalf("ownership journal: %q, %v", data, err)
				}
			}
			exportJSON([]IterResult{res}, &cfg)
			data, err := os.ReadFile(cfg.Output)
			if err != nil {
				t.Fatal(err)
			}
			var report struct {
				Config map[string]json.RawMessage
				Raw    []map[string]json.RawMessage
			}
			if err = json.Unmarshal(data, &report); err != nil {
				t.Fatal(err)
			}
			protocol, hasProtocol := report.Config["selection_window"]
			stamp, hasStamp := report.Raw[0]["create_return_mono_ns"]
			if hasProtocol != enabled || hasStamp != enabled {
				t.Fatalf("unexpected protocol %s or timestamp %s", protocol, stamp)
			}
			if enabled && (string(protocol) != `"create-return-monotonic-v1"` || string(stamp) != fmt.Sprint(res.CreateReturnMonoNS)) {
				t.Fatalf("unexpected JSON for training clock: %s %s", protocol, stamp)
			}
		})
	}
}
