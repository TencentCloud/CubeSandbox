package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

type IterResult struct {
	Seq      int
	CreateMs float64
	DeleteMs float64
	Err      string

	// Scheduled-workload diagnostics. All zero in legacy mode.
	TemplateID         string
	ScheduledArrivalMs float64 // planned arrival offset from bench start
	ActualStartMs      float64 // actual goroutine start offset from bench start
	SchedDelayMs       float64 // ActualStartMs - ScheduledArrivalMs (queueing delay)
	LifetimeMs         float64
}

const maxRespBodyBytes = 1 << 20

type createResp struct {
	SandboxID string `json:"sandboxID"`
}

func elapsedMs(start time.Time) float64 {
	return float64(time.Since(start).Microseconds()) / 1000.0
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
	createStart := time.Now()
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
	if err != nil {
		r.CreateMs = elapsedMs(createStart)
		r.Err = fmt.Sprintf("create: %v", err)
		return r
	}

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxRespBodyBytes+1))
	resp.Body.Close()
	if err != nil {
		r.CreateMs = elapsedMs(createStart)
		r.Err = fmt.Sprintf("create response body: %v", err)
		return r
	}
	if len(respBody) > maxRespBodyBytes {
		r.CreateMs = elapsedMs(createStart)
		r.Err = fmt.Sprintf("create response body exceeds %d bytes", maxRespBodyBytes)
		return r
	}
	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		r.CreateMs = elapsedMs(createStart)
		msg := string(respBody)
		if len(msg) > 200 {
			msg = msg[:200]
		}
		r.Err = fmt.Sprintf("create HTTP %d: %s", resp.StatusCode, msg)
		return r
	}

	var cr createResp
	if err := json.Unmarshal(respBody, &cr); err != nil {
		r.CreateMs = elapsedMs(createStart)
		r.Err = fmt.Sprintf("create json decode: %v", err)
		return r
	}
	sandboxID := strings.TrimSpace(cr.SandboxID)
	if sandboxID == "" {
		r.CreateMs = elapsedMs(createStart)
		r.Err = "create response missing sandboxID"
		return r
	}
	// A successful create is complete only after the full response has been read,
	// decoded, and validated so this latency has the same completion boundary as
	// the run-level wall time and throughput numerator.
	r.CreateMs = elapsedMs(createStart)

	// DELETE
	if cfg.Mode == "create-delete" {
		if deleteDelay > 0 {
			time.Sleep(deleteDelay)
		}
		deleteStart := time.Now()
		dreq, err := http.NewRequest("DELETE", apiURL+"/sandboxes/"+url.PathEscape(sandboxID), nil)
		if err != nil {
			r.Err = fmt.Sprintf("delete request build: %v", err)
			return r
		}
		for k, v := range cfg.requestHeaders {
			dreq.Header.Set(k, v)
		}
		dresp, err := client.Do(dreq)
		if err != nil {
			r.DeleteMs = elapsedMs(deleteStart)
			r.Err = fmt.Sprintf("delete: %v", err)
			return r
		}
		// Drain the delete response body so HTTP keep-alive connections can be
		// reused and DeleteMs covers the full response boundary.
		_, drainErr := io.Copy(io.Discard, io.LimitReader(dresp.Body, maxRespBodyBytes))
		dresp.Body.Close()
		r.DeleteMs = elapsedMs(deleteStart)
		if drainErr != nil {
			r.Err = fmt.Sprintf("delete response body: %v", drainErr)
			return r
		}
		if dresp.StatusCode != 200 && dresp.StatusCode != 204 {
			r.Err = fmt.Sprintf("delete HTTP %d", dresp.StatusCode)
			return r
		}
	}

	return r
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
	body, err := buildCreateRequestBodyWithTimeout(sr.TemplateID, cfg.hostMountValue, cfg.NetworkPolicy, timeoutS)
	if err != nil {
		return IterResult{Seq: sr.Seq, Err: fmt.Sprintf("create request body build: %v", err)}
	}
	return doBenchCycle(client, cfg, body, sr.Seq, sr.Lifetime)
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
