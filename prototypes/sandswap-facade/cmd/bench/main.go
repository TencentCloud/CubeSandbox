// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// Command bench is the Phase 0 measurement harness for the Sandswap facade.
//
// It creates SandFS instances and measures, against the gateway directly and
// through the facade's envd-compatible surface:
//
//   - SandFS create/delete latency (the "sandbox create" cost)
//   - cold command latency (idle longer than the sticky lease: mount + exec)
//   - warm command latency (back-to-back calls inside the sticky lease)
//   - file write/read/stat/list latency through the facade
//   - the facade's own overhead (direct vs facade, same command)
//   - the pool state after an idle period (heartbeat-sampled; the cold series
//     is the resolution-independent evidence that idle sandboxes hold no VM)
//
// Results are printed as a Markdown table on stdout.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/prototypes/sandswap-facade/internal/connect"
	"github.com/tencentcloud/CubeSandbox/prototypes/sandswap-facade/internal/sandswap"
)

type series struct {
	name    string
	samples []time.Duration
}

func (s *series) add(d time.Duration) { s.samples = append(s.samples, d) }

func pct(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	i := int(float64(len(sorted)-1) * p)
	return sorted[i]
}

func (s *series) row() string {
	if len(s.samples) == 0 {
		return "| " + s.name + " | 0 | - | - | - | - | - |"
	}
	c := append([]time.Duration(nil), s.samples...)
	sort.Slice(c, func(i, j int) bool { return c[i] < c[j] })
	ms := func(d time.Duration) string { return fmt.Sprintf("%.2f", float64(d.Microseconds())/1000) }
	return fmt.Sprintf("| %s | %d | %s | %s | %s | %s | %s |",
		s.name, len(c), ms(c[0]), ms(pct(c, 0.5)), ms(pct(c, 0.9)), ms(pct(c, 0.99)), ms(c[len(c)-1]))
}

func main() {
	var (
		agentAddr  = flag.String("agent", "http://127.0.0.1:3000", "gateway agent API")
		humanAddr  = flag.String("human", "http://127.0.0.1:3100", "gateway human API")
		facadeAddr = flag.String("facade", "http://127.0.0.1:49984", "running facade")
		bindings   = flag.String("bindings", "bindings.json", "bindings file the facade reloads")
		template   = flag.String("template", "p0:v1", "overlay template ref")
		mode       = flag.String("mode", "overlay", "sandfs mode: overlay|flat")
		createN    = flag.Int("create-n", 20, "SandFS instances to create/delete for the create series")
		execN      = flag.Int("exec-n", 30, "commands per latency series")
		coldPause  = flag.Duration("cold-pause", 1*time.Second, "idle time before each cold exec (must exceed the sticky lease + async unmount)")
		apiKey     = flag.String("api-key", "", "reuse an existing agent api key (skips agent create; requires -agent-id)")
		agentIDFlg = flag.String("agent-id", "", "agent id that owns -api-key")
		keep       = flag.Bool("keep", false, "keep the agent + sandbox used for exec series")
		domain     = flag.String("domain", "p0.local", "sandbox domain used in the Host header toward the facade")
		vcpus      = flag.Uint("vcpus", 0, "minimum vCPUs requested per SandFS (0 = any pool VM)")
		memoryMB   = flag.Uint64("memory-mb", 0, "minimum memory per SandFS in MB (0 = any pool VM)")
	)
	flag.Parse()
	logf := func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) }

	gw := sandswap.New(*agentAddr, *humanAddr)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	// --- identity ---------------------------------------------------------
	key := *apiKey
	agentID := *agentIDFlg
	if key != "" && agentID == "" {
		fatalf("-api-key requires -agent-id")
	}
	if key == "" {
		a, err := gw.CreateAgent(ctx, "bench")
		fatal(err, "create agent")
		key, agentID = a.APIKey, a.AgentID
		logf("agent %s created", agentID)
	}

	// --- create / delete series ------------------------------------------
	var sCreate, sDelete series
	sCreate.name, sDelete.name = "SandFS create ("+*mode+")", "SandFS delete"
	var keepID string
	for i := 0; i < *createN; i++ {
		t0 := time.Now()
		sf, err := gw.CreateSandfs(ctx, sandswap.HumanCreateSandfs{
			AgentID: agentID, Name: fmt.Sprintf("bench-%d", i), Template: *template, Mode: *mode, VCPUs: uint32(*vcpus), MemoryMB: *memoryMB,
		})
		fatal(err, "create sandfs")
		sCreate.add(time.Since(t0))
		if keepID == "" {
			keepID = sf.SandfsID
			continue
		}
		t0 = time.Now()
		fatal(gw.DeleteSandfs(ctx, sf.SandfsID), "delete sandfs")
		sDelete.add(time.Since(t0))
	}
	logf("create series done (%d), exec sandbox %s", *createN, keepID)

	// --- warm-up (also absorbs the first cold-cache tax of a fresh volume) --
	_, err := gw.Execute(ctx, key, sandswap.ExecuteRequest{SandfsID: keepID, Code: "true", Language: "shell"})
	fatal(err, "warm-up exec")

	// --- direct: cold and warm ---------------------------------------------
	var sCold, sWarm, sFacadeCold, sFacadeWarm series
	sCold.name, sWarm.name = "exec cold, direct gateway", "exec warm, direct gateway"
	cmd := `echo bench`
	for i := 0; i < *execN; i++ {
		time.Sleep(*coldPause)
		t0 := time.Now()
		resp, err := gw.Execute(ctx, key, sandswap.ExecuteRequest{SandfsID: keepID, Code: cmd, Language: "shell"})
		fatal(err, "cold exec")
		checkDone(resp)
		sCold.add(time.Since(t0))
	}
	for i := 0; i < *execN; i++ {
		t0 := time.Now()
		resp, err := gw.Execute(ctx, key, sandswap.ExecuteRequest{SandfsID: keepID, Code: cmd, Language: "shell"})
		fatal(err, "warm exec")
		checkDone(resp)
		sWarm.add(time.Since(t0))
	}

	// --- direct with envd's argv (bash -l -c): isolates the login-shell cost ---
	var sWarmLogin series
	sWarmLogin.name = "exec warm, direct gateway (bash -l -c, envd argv)"
	for i := 0; i < *execN; i++ {
		t0 := time.Now()
		resp, err := gw.Execute(ctx, key, sandswap.ExecuteRequest{SandfsID: keepID, Code: "exec /bin/bash -l -c 'echo bench'", Language: "shell"})
		fatal(err, "warm exec (login shell)")
		checkDone(resp)
		sWarmLogin.add(time.Since(t0))
	}

	// --- via facade (envd Connect surface) ---------------------------------
	sandboxID := "phase0bench" + fmt.Sprint(time.Now().UnixNano()%100000)
	bindingsPath := *bindings
	fatal(os.WriteFile(bindingsPath, []byte(fmt.Sprintf(
		`{"%s":{"sandfs_id":"%s","api_key":"%s"}}`+"\n", sandboxID, keepID, key)), 0o600), "write bindings")
	time.Sleep(200 * time.Millisecond) // let the facade reload
	host := fmt.Sprintf("49983-%s.%s", sandboxID, *domain)
	sFacadeCold.name, sFacadeWarm.name = "exec cold, via facade (envd Start)", "exec warm, via facade (envd Start)"
	for i := 0; i < *execN; i++ {
		time.Sleep(*coldPause)
		t0 := time.Now()
		code, err := facadeStart(ctx, *facadeAddr, host, "echo bench", nil, "", 0)
		fatal(err, "facade cold exec")
		if code != 0 {
			fatalf("facade cold exec exit code %d", code)
		}
		sFacadeCold.add(time.Since(t0))
	}
	for i := 0; i < *execN; i++ {
		t0 := time.Now()
		code, err := facadeStart(ctx, *facadeAddr, host, "echo bench", nil, "", 0)
		fatal(err, "facade warm exec")
		if code != 0 {
			fatalf("facade warm exec exit code %d", code)
		}
		sFacadeWarm.add(time.Since(t0))
	}

	// --- file ops via facade ----------------------------------------------
	var sFileW, sFileR, sFileStat, sFileList series
	sFileW.name, sFileR.name, sFileStat.name, sFileList.name = "file write, via facade (POST /files)", "file read, via facade (GET /files)", "file stat, via facade (Filesystem/Stat)", "file list, via facade (Filesystem/ListDir)"
	hc := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 64}}
	for i := 0; i < *execN; i++ {
		t0 := time.Now()
		fatal(facadeFilesPost(ctx, hc, *facadeAddr, host, "/workspace/bench.txt", []byte("hello phase0")), "facade file write")
		sFileW.add(time.Since(t0))
		t0 = time.Now()
		_, err := facadeFilesGet(ctx, hc, *facadeAddr, host, "/workspace/bench.txt")
		fatal(err, "facade file read")
		sFileR.add(time.Since(t0))
		t0 = time.Now()
		_, err = facadeUnary(ctx, hc, *facadeAddr, host, "Stat", map[string]any{"path": "/workspace/bench.txt"})
		fatal(err, "facade stat")
		sFileStat.add(time.Since(t0))
		t0 = time.Now()
		_, err = facadeUnary(ctx, hc, *facadeAddr, host, "ListDir", map[string]any{"path": "/workspace"})
		fatal(err, "facade list")
		sFileList.add(time.Since(t0))
	}

	// --- pool state after the cold pause -------------------------------------
	// active_sandfs is sampled by the sandlot per HEARTBEAT (seconds), so it
	// cannot observe the 3 ms sticky window; it is reported as a coarse
	// sanity check only. The resolution-independent evidence that the VM was
	// handed back is the cold series itself: after coldPause the next command
	// pays the mount cost again (compare "exec cold" vs "exec warm").
	time.Sleep(*coldPause)
	st, statsErr := gw.Stats(ctx)

	// --- report --------------------------------------------------------------
	fmt.Println("## Phase 0 measurements")
	fmt.Println()
	fmt.Printf("template `%s` (mode %s), %d create/delete, %d execs per series, cold pause %s, host: %s\n",
		*template, *mode, *createN, *execN, *coldPause, hostname())
	fmt.Println()
	fmt.Println("| Series | n | min (ms) | p50 (ms) | p90 (ms) | p99 (ms) | max (ms) |")
	fmt.Println("|---|---:|---:|---:|---:|---:|---:|")
	for _, s := range []*series{&sCreate, &sDelete, &sCold, &sWarm, &sWarmLogin, &sFacadeCold, &sFacadeWarm, &sFileW, &sFileR, &sFileStat, &sFileList} {
		fmt.Println(s.row())
	}
	fmt.Println()
	if statsErr != nil {
		fmt.Printf("pool after the cold pause: stats unavailable (%v)\n", statsErr)
	} else {
		fmt.Printf("pool after the cold pause (heartbeat-sampled): active_sandfs=%d clean_vms=%d total_vms=%d\n",
			st.ActiveSandfs(), st.Totals.CleanVMs, st.Totals.TotalVMs)
	}
	if *keep {
		fmt.Printf("\nkept agent %s and sandbox %s (sandfs %s, key %s)\n", agentID, sandboxID, keepID, key)
		return
	}
	_ = gw.DeleteSandfs(ctx, keepID)
	if agentID != "" {
		_ = gw.DeleteAgent(ctx, agentID)
	}
	_ = os.Remove(bindingsPath)
}

func hostname() string {
	h, _ := os.Hostname()
	return h
}

func checkDone(resp *sandswap.ExecuteResponse) {
	if resp.Status != "done" || resp.ExitCode != 0 {
		fatalf("unexpected exec result: status=%s exit=%d stdout=%q stderr=%q", resp.Status, resp.ExitCode, resp.Stdout, resp.Stderr)
	}
}

func fatal(err error, what string) {
	if err != nil {
		fatalf("%s: %v", what, err)
	}
}

func fatalf(f string, a ...any) {
	fmt.Fprintf(os.Stderr, "bench: "+f+"\n", a...)
	os.Exit(1)
}

// --- envd Connect client helpers ------------------------------------------

type startRequest struct {
	Process struct {
		Cmd  string            `json:"cmd"`
		Args []string          `json:"args"`
		Envs map[string]string `json:"envs"`
		Cwd  string            `json:"cwd"`
	} `json:"process"`
	Stdin bool `json:"stdin"`
}

// facadeStart reproduces what the SDK does for commands.run.
func facadeStart(ctx context.Context, base, host, cmd string, envs map[string]string, cwd string, timeoutMS int) (int, error) {
	var req startRequest
	req.Process.Cmd = "/bin/bash"
	req.Process.Args = []string{"-l", "-c", cmd}
	req.Process.Envs = envs
	req.Process.Cwd = cwd
	payload, _ := json.Marshal(&req)
	body := connect.Encode(0, payload)
	hreq, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/process.Process/Start", bytes.NewReader(body))
	hreq.Host = host
	hreq.Header.Set("Content-Type", connect.ContentTypeStream)
	hreq.Header.Set("Connect-Protocol-Version", "1")
	hreq.Header.Set("Connect-Content-Encoding", "identity")
	if timeoutMS > 0 {
		hreq.Header.Set("Connect-Timeout-Ms", fmt.Sprint(timeoutMS))
	}
	hc := clientFor(base)
	resp, err := hc.Do(hreq)
	if err != nil {
		return -1, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return -1, fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	dec := connect.NewDecoder(resp.Body)
	var stdout, stderr bytes.Buffer
	exit := -1
	for {
		env, err := dec.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return -1, err
		}
		if env.EndOfStream() {
			if len(env.Data) > 0 {
				var se connect.StreamError
				_ = json.Unmarshal(env.Data, &se)
				if se.Error.Code != "" {
					return -1, fmt.Errorf("%s: %s", se.Error.Code, se.Error.Message)
				}
			}
			continue
		}
		var msg struct {
			Event struct {
				Data *struct {
					Stdout string `json:"stdout"`
					Stderr string `json:"stderr"`
				} `json:"data"`
				End *struct {
					ExitCode int    `json:"exitCode"`
					Exited   bool   `json:"exited"`
					Status   string `json:"status"`
					Error    string `json:"error"`
				} `json:"end"`
			} `json:"event"`
		}
		if err := json.Unmarshal(env.Data, &msg); err != nil {
			return -1, err
		}
		if msg.Event.Data != nil {
			if b, err := base64.StdEncoding.DecodeString(msg.Event.Data.Stdout); err == nil {
				stdout.Write(b)
			}
			if b, err := base64.StdEncoding.DecodeString(msg.Event.Data.Stderr); err == nil {
				stderr.Write(b)
			}
		}
		if msg.Event.End != nil {
			exit = msg.Event.End.ExitCode
		}
	}
	_ = stdout
	_ = stderr
	return exit, nil
}

var clients = map[string]*http.Client{}

func clientFor(base string) *http.Client {
	if c, ok := clients[base]; ok {
		return c
	}
	c := &http.Client{Transport: &http.Transport{MaxIdleConns: 64, MaxIdleConnsPerHost: 64}}
	clients[base] = c
	return c
}

func facadeFilesPost(ctx context.Context, hc *http.Client, base, host, p string, data []byte) error {
	hreq, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/files?path="+p+"&username=root", bytes.NewReader(data))
	hreq.Host = host
	hreq.Header.Set("Content-Type", connect.ContentTypeOctets)
	resp, err := hc.Do(hreq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

func facadeFilesGet(ctx context.Context, hc *http.Client, base, host, p string) ([]byte, error) {
	hreq, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/files?path="+p+"&username=root", nil)
	hreq.Host = host
	resp, err := hc.Do(hreq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}

func facadeUnary(ctx context.Context, hc *http.Client, base, host, method string, payload map[string]any) (map[string]any, error) {
	body, _ := json.Marshal(payload)
	hreq, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/filesystem.Filesystem/"+method, bytes.NewReader(body))
	hreq.Host = host
	hreq.Header.Set("Content-Type", connect.ContentTypeJSON)
	hreq.Header.Set("Connect-Protocol-Version", "1")
	resp, err := hc.Do(hreq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	out := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
	}
	return out, nil
}
