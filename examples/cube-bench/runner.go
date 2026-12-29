package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"regexp"
	"sync"
	"time"
)

type IterResult struct {
	Seq                int
	SandboxID          string
	CreateMs           float64
	CreateReturnMonoNS int64 // Linux training clock, sampled at the CreateMs boundary.
	DeleteMs           float64
	Err                string

	// Scheduled-workload diagnostics. All zero in legacy mode.
	TemplateID         string
	ScheduledArrivalMs float64 // planned arrival offset from bench start
	ActualStartMs      float64 // actual goroutine start offset from bench start
	SchedDelayMs       float64 // ActualStartMs - ScheduledArrivalMs (queueing delay)
	LifetimeMs         float64
}

type createResp struct {
	SandboxID string `json:"sandboxID"`
}

func benchOne(client *http.Client, cfg *Config, seq int) IterResult {
	return doBenchCycle(client, cfg, cfg.requestBody, seq, 0)
}

// doBenchCycle runs one create(+delete) cycle with an explicit request body.
// deleteDelay > 0 makes the client wait that long after a successful create
// before issuing the DELETE (scheduled lifetime); 0 deletes immediately.
func doBenchCycle(client *http.Client, cfg *Config, body []byte, seq int, deleteDelay time.Duration) IterResult {
	r := IterResult{Seq: seq}
	apiURL := cfg.APIURL

	// CREATE
	t0 := time.Now()
	var startMonoNS int64
	if cfg.OwnedIDsFile != "" {
		startMonoNS = trainingMonotonicNS()
	}
	req, err := http.NewRequest("POST", apiURL+"/sandboxes", bytes.NewReader(body))
	if err != nil {
		r.Err = fmt.Sprintf("create request build: %v", err)
		return r
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range cfg.requestHeaders {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	if startMonoNS > 0 {
		// Use one end observation for both the latency and the training cutoff.
		if end := trainingMonotonicNS(); end >= startMonoNS {
			r.CreateReturnMonoNS = end
			r.CreateMs = float64((end-startMonoNS)/1000) / 1000.0
		}
	}
	if r.CreateReturnMonoNS == 0 {
		r.CreateMs = float64(time.Since(t0).Microseconds()) / 1000.0
	}
	if err != nil {
		r.Err = fmt.Sprintf("create: %v", err)
		return r
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		msg := string(respBody)
		if len(msg) > 200 {
			msg = msg[:200]
		}
		r.Err = fmt.Sprintf("create HTTP %d: %s", resp.StatusCode, msg)
		return r
	}

	var cr createResp
	if err := json.Unmarshal(respBody, &cr); err != nil {
		r.Err = fmt.Sprintf("create json decode: %v", err)
		return r
	}
	r.SandboxID = cr.SandboxID
	if cfg.OwnedIDsFile != "" {
		// Use the same ID grammar as the training worker's journal reader.
		if !ownedSandboxID.MatchString(cr.SandboxID) {
			r.Err = fmt.Sprintf("ownership journal: invalid created sandbox ID %q", cr.SandboxID)
			return r
		}
		if err := journalOwnedID(cfg.OwnedIDsFile, cr.SandboxID); err != nil {
			r.Err = fmt.Sprintf("ownership journal for %q: %v", cr.SandboxID, err)
			// The worker cannot recover this create from the journal.
			// Release it now, including in create-only mode.
			if r.DeleteMs, err = deleteSandbox(client, cfg, cr.SandboxID); err != nil {
				r.Err += "; cleanup failed: " + err.Error()
			}
			return r
		}
	}

	if cfg.Mode == "create-delete" && cr.SandboxID != "" {
		if deleteDelay > 0 {
			time.Sleep(deleteDelay)
		}
		if r.DeleteMs, err = deleteSandbox(client, cfg, cr.SandboxID); err != nil {
			r.Err = err.Error()
		}
	}

	return r
}

func deleteSandbox(client *http.Client, cfg *Config, id string) (float64, error) {
	start := time.Now()
	req, err := http.NewRequest(http.MethodDelete, cfg.APIURL+"/sandboxes/"+id, nil)
	if err != nil {
		return 0, fmt.Errorf("delete request build: %w", err)
	}
	for k, v := range cfg.requestHeaders {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	ms := float64(time.Since(start).Microseconds()) / 1000.0
	if err != nil {
		return ms, fmt.Errorf("delete: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return ms, fmt.Errorf("delete HTTP %d", resp.StatusCode)
	}
	return ms, nil
}

// benchOneScheduled runs one pre-generated request: per-request template,
// server-side TTL hint (timeout = lifetime + 60s), and a client-side DELETE
// once the lifetime elapses.
func benchOneScheduled(client *http.Client, cfg *Config, sr ScheduledRequest) IterResult {
	var timeoutS *int64
	if sr.Lifetime > 0 {
		t := int64(sr.Lifetime.Seconds()) + 60
		timeoutS = &t
	}
	body, err := cfg.buildCreateRequestBody(sr.TemplateID, timeoutS)
	if err != nil {
		return IterResult{Seq: sr.Seq, Err: fmt.Sprintf("create request body build: %v", err)}
	}
	return doBenchCycle(client, cfg, body, sr.Seq, sr.Lifetime)
}

var ownedSandboxID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// Different benchmark workers open the same journal independently. Serialize
// checking its previous record with the append, including on short writes.
var ownedJournalMu sync.Mutex

func journalOwnedID(path, id string) (err error) {
	ownedJournalMu.Lock()
	defer ownedJournalMu.Unlock()
	file, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	record := id + "\n"
	if info.Size() == 0 {
		if os.Getenv("CUBE_TRAINING_OWNED_JOURNAL") == "guarded-v1" {
			record = "# cube-bench guarded-v1\n" + record
		}
	} else {
		var last [1]byte
		if _, err := file.ReadAt(last[:], info.Size()-1); err != nil {
			return err
		}
		if last[0] != '\n' {
			return errors.New("incomplete previous ownership record")
		}
	}
	if _, err := file.WriteString(record); err != nil {
		return err
	}
	return file.Sync()
}

func benchOneDry(cfg *Config, seq int) IterResult {
	r := IterResult{Seq: seq}

	createLat := cfg.DryLatencyMean + cfg.DryLatencyStd*rand.NormFloat64()
	if createLat < 1 {
		createLat = 1
	}
	time.Sleep(time.Duration(createLat * float64(time.Millisecond)))
	r.CreateMs = createLat

	if rand.Float64() < cfg.DryErrorRate {
		r.Err = fmt.Sprintf("simulated error (seq=%d)", seq)
		return r
	}

	if cfg.Mode == "create-delete" {
		deleteLat := cfg.DryLatencyMean*0.4 + cfg.DryLatencyStd*0.5*rand.NormFloat64()
		if deleteLat < 1 {
			deleteLat = 1
		}
		time.Sleep(time.Duration(deleteLat * float64(time.Millisecond)))
		r.DeleteMs = deleteLat
	}

	return r
}

// benchOneDryScheduled simulates one scheduled request. Randomness comes from
// a per-request rng derived from (seed, seq), so a fixed --seed reproduces the
// exact same latencies/errors regardless of goroutine scheduling.
func benchOneDryScheduled(cfg *Config, sr ScheduledRequest) IterResult {
	rng := rand.New(rand.NewSource(cfg.Seed*1000003 + int64(sr.Seq) + 1))
	r := IterResult{Seq: sr.Seq}

	createLat := cfg.DryLatencyMean + cfg.DryLatencyStd*rng.NormFloat64()
	if createLat < 1 {
		createLat = 1
	}
	time.Sleep(time.Duration(createLat * float64(time.Millisecond)))
	r.CreateMs = createLat

	if rng.Float64() < cfg.DryErrorRate {
		r.Err = fmt.Sprintf("simulated error (seq=%d)", sr.Seq)
		return r
	}

	if cfg.Mode == "create-delete" {
		if sr.Lifetime > 0 {
			time.Sleep(sr.Lifetime)
		}
		deleteLat := cfg.DryLatencyMean*0.4 + cfg.DryLatencyStd*0.5*rng.NormFloat64()
		if deleteLat < 1 {
			deleteLat = 1
		}
		time.Sleep(time.Duration(deleteLat * float64(time.Millisecond)))
		r.DeleteMs = deleteLat
	}

	return r
}

func newHTTPClient(concurrency int) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:        concurrency + 20,
			MaxIdleConnsPerHost: concurrency + 20,
			MaxConnsPerHost:     concurrency + 20,
			IdleConnTimeout:     90 * time.Second,
		},
		Timeout: 120 * time.Second,
	}
}

// RunWarmup completes before the benchmark UI starts so its output cannot
// interfere with Bubble Tea's terminal rendering. Warmup time is intentionally
// excluded from the measured benchmark duration.
func RunWarmup(cfg *Config, out io.Writer) *http.Client {
	if cfg.DryRun || cfg.Warmup == 0 {
		return nil
	}

	client := newHTTPClient(cfg.Concurrency)
	for i := 0; i < cfg.Warmup; i++ {
		r := benchOne(client, cfg, 0)
		if r.Err == "" {
			fmt.Fprintf(out, "    warmup [%d/%d] ok\n", i+1, cfg.Warmup)
		} else {
			fmt.Fprintf(out, "    warmup [%d/%d] failed: %s\n", i+1, cfg.Warmup, r.Err)
		}
	}
	fmt.Fprintln(out)
	return client
}

func RunBenchmark(cfg *Config, resultCh chan<- IterResult, client *http.Client) {
	sem := make(chan struct{}, cfg.Concurrency)
	var wg sync.WaitGroup

	if !cfg.DryRun && client == nil {
		client = newHTTPClient(cfg.Concurrency)
	}

	for i := 0; i < cfg.Total; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(seq int) {
			defer wg.Done()
			defer func() { <-sem }()
			var r IterResult
			if cfg.DryRun {
				r = benchOneDry(cfg, seq)
			} else {
				r = benchOne(client, cfg, seq)
			}
			resultCh <- r
		}(i + 1)
	}

	wg.Wait()
	close(resultCh)
}

// RunScheduled dispatches a pre-generated request sequence: the dispatcher
// sleeps until each request's scheduled arrival offset, then blocks on the
// concurrency semaphore before releasing the goroutine. The gap between
// scheduled arrival and actual goroutine start is reported as SchedDelayMs.
func RunScheduled(cfg *Config, sched []ScheduledRequest, resultCh chan<- IterResult, client *http.Client) {
	sem := make(chan struct{}, cfg.Concurrency)
	var wg sync.WaitGroup

	if !cfg.DryRun && client == nil {
		client = newHTTPClient(cfg.Concurrency)
	}

	benchStart := time.Now()
	for i := range sched {
		sr := sched[i]
		if d := time.Until(benchStart.Add(sr.ArrivalOffset)); d > 0 {
			time.Sleep(d)
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(sr ScheduledRequest, actualStart time.Duration) {
			defer wg.Done()
			defer func() { <-sem }()
			var r IterResult
			if cfg.DryRun {
				r = benchOneDryScheduled(cfg, sr)
			} else {
				r = benchOneScheduled(client, cfg, sr)
			}
			r.TemplateID = sr.TemplateID
			r.ScheduledArrivalMs = float64(sr.ArrivalOffset.Microseconds()) / 1000.0
			r.ActualStartMs = float64(actualStart.Microseconds()) / 1000.0
			r.SchedDelayMs = r.ActualStartMs - r.ScheduledArrivalMs
			r.LifetimeMs = float64(sr.Lifetime.Microseconds()) / 1000.0
			resultCh <- r
		}(sr, time.Since(benchStart))
	}

	wg.Wait()
	close(resultCh)
}
