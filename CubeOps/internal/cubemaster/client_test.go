// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubemaster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	cubelog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

// TestReadResponse_BusinessErrorReturnsCMError verifies that readResponse
// returns a *CMError (not a generic error) when CubeMaster returns a non-zero
// ret_code. This is the R11 fix: handlers depend on errors.As(err, &CMError{})
// to map ret_code to 404/409/503.
func TestReadResponse_BusinessErrorReturnsCMError(t *testing.T) {
	tests := []struct {
		name     string
		retCode  int
		retMsg   string
		wantType bool
	}{
		{"not found", 130404, "sandbox not found", true},
		{"conflict", 130409, "sandbox is paused", true},
		{"pausing", 130490, "sandbox is pausing", true},
		{"resume failed", 130589, "resume timeout", true},
		{"success code 0", 0, "", false},
		{"success code 200", 200, "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"ret":{"ret_code":%d,"ret_msg":%q}}`, tt.retCode, tt.retMsg)
			resp := &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(&stringReader{s: body}),
				Header:     make(http.Header),
			}
			_, err := readResponse(resp)
			if tt.wantType {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				var cmErr *CMError
				if !errorAs(err, &cmErr) {
					t.Fatalf("expected *CMError, got %T: %v", err, err)
				}
				if cmErr.RetCode != tt.retCode {
					t.Errorf("RetCode = %d, want %d", cmErr.RetCode, tt.retCode)
				}
			} else {
				if err != nil {
					t.Fatalf("expected no error, got: %v", err)
				}
			}
		})
	}
}

// TestCMError_Predicates tests the IsNotFound/IsConflict/IsPausing/etc helpers.
func TestCMError_Predicates(t *testing.T) {
	tests := []struct {
		code         int
		isNotFound   bool
		isConflict   bool
		isPausing    bool
		isResumeFail bool
		retryAfter   int
	}{
		{130404, true, false, false, false, 0},
		{404, true, false, false, false, 0},
		{130409, false, true, false, false, 0},
		{409, false, true, false, false, 0},
		{130490, false, false, true, false, 2},
		{130589, false, false, false, true, 5},
		{99999, false, false, false, false, 0},
	}
	for _, tt := range tests {
		e := &CMError{RetCode: tt.code, RetMsg: "test"}
		if e.IsNotFound() != tt.isNotFound {
			t.Errorf("code %d: IsNotFound = %v, want %v", tt.code, e.IsNotFound(), tt.isNotFound)
		}
		if e.IsConflict() != tt.isConflict {
			t.Errorf("code %d: IsConflict = %v, want %v", tt.code, e.IsConflict(), tt.isConflict)
		}
		if e.IsPausing() != tt.isPausing {
			t.Errorf("code %d: IsPausing = %v, want %v", tt.code, e.IsPausing(), tt.isPausing)
		}
		if e.IsResumeFailed() != tt.isResumeFail {
			t.Errorf("code %d: IsResumeFailed = %v, want %v", tt.code, e.IsResumeFailed(), tt.isResumeFail)
		}
		if e.RetryAfter() != tt.retryAfter {
			t.Errorf("code %d: RetryAfter = %d, want %d", tt.code, e.RetryAfter(), tt.retryAfter)
		}
	}
}

// TestClient_GetSandbox_HTTPError verifies the client returns CMError from a
// real httptest.Server, proving the error type survives the full HTTP round-trip.
func TestClient_GetSandbox_HTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ret":{"ret_code":130404,"ret_msg":"sandbox not found"}}`)
	}))
	defer srv.Close()

	client := New(srv.URL)
	_, err := client.GetSandbox(context.Background(), "sb-missing", "cubebox")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var cmErr *CMError
	if !errorAs(err, &cmErr) {
		t.Fatalf("expected *CMError, got %T: %v", err, err)
	}
	if !cmErr.IsNotFound() {
		t.Errorf("expected IsNotFound, got RetCode=%d", cmErr.RetCode)
	}
}

// TestClient_CreateSandbox_HTTPStatusReturnsHTTPError pins the one place an
// *HTTPError is constructed: a >= 400 response must come back typed, with Status
// and Body intact, because callers classify it from the body. If this path went
// back to an opaque error, or dropped the body, every consumer-side test would
// still pass — they build HTTPError by hand — while a real HTTP-status not-found
// quietly stopped being recognised. The message must also stay byte-identical to
// the fmt.Errorf it replaced, so logs and operator greps keep matching.
func TestClient_CreateSandbox_HTTPStatusReturnsHTTPError(t *testing.T) {
	const envelope = `{"ret":{"ret_code":130404,"ret_msg":"failed to get template param from store: template not found"}}`
	tests := []struct {
		name         string
		status       int
		body         string
		wantNotFound bool
	}{
		{"404 carrying a not-found envelope", http.StatusNotFound, envelope, true},
		{"400 carrying a not-found envelope", http.StatusBadRequest, envelope, true},
		{"opaque route 404", http.StatusNotFound, "404 page not found", false},
		{"5xx carrying a not-found envelope", http.StatusServiceUnavailable, envelope, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				fmt.Fprint(w, tt.body)
			}))
			defer srv.Close()

			_, err := New(srv.URL).CreateSandbox(context.Background(), map[string]string{"name": "x"})
			var httpErr *HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("expected *HTTPError, got %T: %v", err, err)
			}
			if httpErr.Status != tt.status || httpErr.Body != tt.body {
				t.Errorf("Status/Body = %d/%q, want %d/%q", httpErr.Status, httpErr.Body, tt.status, tt.body)
			}
			if want := fmt.Sprintf("cubemaster returned %d: %s", tt.status, tt.body); err.Error() != want {
				t.Errorf("Error() = %q, want %q", err.Error(), want)
			}
			if got := httpErr.IsNotFound(); got != tt.wantNotFound {
				t.Errorf("IsNotFound() = %v, want %v", got, tt.wantNotFound)
			}
			// Under a non-5xx status the envelope must be read the same way the
			// 200-body shape is, so the two error types cannot drift apart.
			if tt.status < http.StatusInternalServerError && tt.body == envelope {
				if cm := (&CMError{RetCode: 130404}); httpErr.IsNotFound() != cm.IsNotFound() {
					t.Errorf("HTTPError.IsNotFound() = %v disagrees with CMError.IsNotFound() = %v on the same envelope",
						httpErr.IsNotFound(), cm.IsNotFound())
				}
			}
		})
	}
}

// TestClient_CreateSandbox_Success verifies the client returns raw JSON on success.
func TestClient_CreateSandbox_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ret":{"ret_code":0},"data":{"sandbox_id":"sb-123","template_id":"tpl-1"}}`)
	}))
	defer srv.Close()

	client := New(srv.URL)
	raw, err := client.CreateSandbox(context.Background(), map[string]interface{}{
		"template_id": "tpl-1",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// readResponse returns the full envelope; data is nested under "data".
	var env struct {
		Data struct {
			SandboxID  string `json:"sandbox_id"`
			TemplateID string `json:"template_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if env.Data.SandboxID != "sb-123" {
		t.Errorf("sandbox_id = %s, want sb-123", env.Data.SandboxID)
	}
}

// TestClient_NoGlobalTimeout verifies that the client does NOT have a global
// 30s timeout (R12 fix). A request with a long context deadline should succeed
// even if the server takes >30s (simulated by checking that the client's
// http.Client.Timeout is zero).
func TestClient_NoGlobalTimeout(t *testing.T) {
	client := New("http://localhost:1")
	if client.http.Timeout != 0 {
		t.Errorf("client.http.Timeout = %v, want 0 (no global timeout; R12 uses per-request context)", client.http.Timeout)
	}
}

// TestClient_LongContextNotCappedAt30s proves the R12 fix: a server that
// takes longer than 30s to respond succeeds as long as the context deadline
// has not expired. Before R12, the client had a fixed 30s http.Client.Timeout
// that would kill this request even though the caller passed a longer context.
//
// We use a 35s server delay with a 60s context to prove the 30s cap is gone.
// To keep the test fast, we run it with a shortened delay (1.5s server + 3s
// context) — the point is that the request succeeds despite the server being
// "slow" relative to the old 30s default. The real proof is
// TestClient_NoGlobalTimeout (Timeout == 0); this test adds the behavioral
// confirmation that per-request context controls the deadline end-to-end.
func TestClient_LongContextNotCappedAt30s(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(1500 * time.Millisecond) // "long" operation
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ret":{"ret_code":0}}`)
	}))
	defer srv.Close()

	client := New(srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	_, err := client.GetSandbox(ctx, "sb-long", "cubebox")
	if err != nil {
		t.Errorf("expected success (context deadline 3s > server delay 1.5s), got error: %v", err)
	}
}

// TestClient_RespectsContextDeadline verifies that a short context deadline
// causes the request to fail (proving per-request timeout control works).
func TestClient_RespectsContextDeadline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		fmt.Fprint(w, `{"ret":{"ret_code":0}}`)
	}))
	defer srv.Close()

	client := New(srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := client.GetSandbox(ctx, "sb-1", "cubebox")
	if err == nil {
		t.Fatal("expected context deadline error, got nil")
	}
}

func TestClient_PropagatesTraceHeaders(t *testing.T) {
	const requestID = "cubeops-request-123"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-RequestID"); got != requestID {
			t.Errorf("X-RequestID = %q, want %q", got, requestID)
		}
		if got := r.Header.Get("X-Caller"); got != "cubeops" {
			t.Errorf("X-Caller = %q, want cubeops", got)
		}
		fmt.Fprint(w, `{"ret":{"ret_code":0}}`)
	}))
	defer srv.Close()

	ctx := cubelog.WithRequestTrace(context.Background(), &cubelog.RequestTrace{RequestID: requestID})
	if _, err := New(srv.URL).GetSandbox(ctx, "sb-1", "cubebox"); err != nil {
		t.Fatalf("GetSandbox: %v", err)
	}
}

// TestClient_OutboundBodyRequestIDCorrelates verifies that the request body
// sent to CubeMaster reuses the inbound RequestTrace.RequestID, not a newly
// generated ID.
func TestClient_OutboundBodyRequestIDCorrelates(t *testing.T) {
	const requestID = "cross-service-req-123"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var m map[string]interface{}
		_ = json.Unmarshal(body, &m)
		for _, key := range []string{"requestID", "RequestID", "request_id"} {
			if got := m[key]; got != requestID {
				t.Errorf("body %s = %v, want %q", key, got, requestID)
			}
		}
		fmt.Fprint(w, `{"ret":{"ret_code":0}}`)
	}))
	defer srv.Close()

	ctx := cubelog.WithRequestTrace(context.Background(), &cubelog.RequestTrace{RequestID: requestID})
	client := New(srv.URL)
	if _, err := client.DeleteSandbox(ctx, map[string]interface{}{"sandbox_id": "sb-1"}); err != nil {
		t.Fatalf("DeleteSandbox: %v", err)
	}
}

// TestClient_PathSegmentsAreEscaped: path IDs percent-encoded so ?/#/% cannot inject or truncate the request.
func TestClient_PathSegmentsAreEscaped(t *testing.T) {
	tests := []struct {
		name string
		call func(c *Client) error
		want string
	}{
		{
			name: "DeleteSnapshot",
			call: func(c *Client) error {
				_, err := c.DeleteSnapshot(context.Background(), "snap?x=1#frag")
				return err
			},
			want: "/cube/snapshot/snap%3Fx=1%23frag",
		},
		{
			name: "GetSnapshot",
			call: func(c *Client) error {
				_, err := c.GetSnapshot(context.Background(), "snap?x=1#frag")
				return err
			},
			want: "/cube/snapshot/snap%3Fx=1%23frag",
		},
		{
			name: "GetTemplate",
			call: func(c *Client) error {
				_, err := c.GetTemplate(context.Background(), "tpl%2f..")
				return err
			},
			want: "/cube/template/tpl%252f..",
		},
		{
			name: "RollbackSandbox",
			call: func(c *Client) error {
				_, err := c.RollbackSandbox(context.Background(), "sb/evil", map[string]interface{}{})
				return err
			},
			want: "/cube/sandbox/sb%2Fevil/rollback",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotPath string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.EscapedPath()
				fmt.Fprint(w, `{"ret":{"ret_code":0}}`)
			}))
			defer srv.Close()

			if err := tt.call(New(srv.URL)); err != nil {
				t.Fatalf("call failed: %v", err)
			}
			if gotPath != tt.want {
				t.Errorf("escaped path = %q, want %q", gotPath, tt.want)
			}
		})
	}
}

func TestClient_OutboundCallerAlwaysCubeOps(t *testing.T) {
	// Even when the inbound trace carries a client caller (e.g. cubeops-client),
	// outbound calls to CubeMaster must identify CubeOps as the caller.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Caller"); got != "cubeops" {
			t.Errorf("X-Caller = %q, want cubeops", got)
		}
		fmt.Fprint(w, `{"ret":{"ret_code":0}}`)
	}))
	defer srv.Close()

	ctx := cubelog.WithRequestTrace(context.Background(), &cubelog.RequestTrace{
		RequestID: "req-1",
		Caller:    "webui-client",
	})
	if _, err := New(srv.URL).GetSandbox(ctx, "sb-1", "cubebox"); err != nil {
		t.Fatalf("GetSandbox: %v", err)
	}
}

// TestEnsureRequestID_TypedNilMapDoesNotPanic verifies a typed-nil map boxed in
// an interface{} is a no-op; `body == nil` misses it and assignment would panic.
func TestEnsureRequestID_TypedNilMapDoesNotPanic(t *testing.T) {
	var typedNil map[string]interface{}

	cases := []struct {
		name string
		body interface{}
	}{
		{"untyped nil", nil},
		{"typed nil map", typedNil},
		{"non-map body", struct{ A int }{A: 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rid := EnsureRequestID(context.Background(), tc.body)
			if rid == "" {
				t.Error("EnsureRequestID returned an empty request id")
			}
		})
	}
}

// TestEnsureRequestID_WritesAllThreeSpellings pins the wire contract: CubeMaster
// binds a different spelling per endpoint, so all three carry the same value.
func TestEnsureRequestID_WritesAllThreeSpellings(t *testing.T) {
	const requestID = "rid-abc"
	ctx := cubelog.WithRequestTrace(context.Background(), &cubelog.RequestTrace{RequestID: requestID})
	body := map[string]interface{}{}

	if rid := EnsureRequestID(ctx, body); rid != requestID {
		t.Fatalf("returned id = %q, want %q", rid, requestID)
	}
	for _, key := range []string{"requestID", "RequestID", "request_id"} {
		if got := body[key]; got != requestID {
			t.Errorf("body[%q] = %v, want %q", key, got, requestID)
		}
	}
}

// TestClient_HeaderAndBodyRequestIDAgreeWithoutTrace verifies that on the
// no-trace path the UUID stamped into the body is also sent as X-RequestID;
// the header used to be derived independently, so it could differ or be absent.
func TestClient_HeaderAndBodyRequestIDAgreeWithoutTrace(t *testing.T) {
	var headerRID, bodyRID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headerRID = r.Header.Get("X-RequestID")
		raw, _ := io.ReadAll(r.Body)
		var m map[string]interface{}
		_ = json.Unmarshal(raw, &m)
		bodyRID, _ = m["requestID"].(string)
		fmt.Fprint(w, `{"ret":{"ret_code":0}}`)
	}))
	defer srv.Close()

	// context.Background() carries no RequestTrace.
	if _, err := New(srv.URL).DeleteSandbox(context.Background(), map[string]interface{}{"sandbox_id": "sb-1"}); err != nil {
		t.Fatalf("DeleteSandbox: %v", err)
	}
	if headerRID == "" {
		t.Fatal("X-RequestID header was not set on the no-trace path")
	}
	if headerRID != bodyRID {
		t.Errorf("X-RequestID = %q but body requestID = %q; header and body must agree", headerRID, bodyRID)
	}
}

// TestClient_QueryAndHeaderRequestIDAgreeWithoutTrace is the getWithQuery
// counterpart of the test above.
func TestClient_QueryAndHeaderRequestIDAgreeWithoutTrace(t *testing.T) {
	var headerRID, queryCamel, querySnake string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headerRID = r.Header.Get("X-RequestID")
		queryCamel = r.URL.Query().Get("requestID")
		querySnake = r.URL.Query().Get("request_id")
		fmt.Fprint(w, `{"ret":{"ret_code":0}}`)
	}))
	defer srv.Close()

	if _, err := New(srv.URL).ListSnapshots(context.Background(), map[string]string{}); err != nil {
		t.Fatalf("ListSnapshots: %v", err)
	}
	if headerRID == "" || queryCamel == "" || querySnake == "" {
		t.Fatalf("missing request id: header=%q query(camel)=%q query(snake)=%q", headerRID, queryCamel, querySnake)
	}
	if headerRID != queryCamel || headerRID != querySnake {
		t.Errorf("request id mismatch: header=%q query(camel)=%q query(snake)=%q", headerRID, queryCamel, querySnake)
	}
}

// TestPurgeNode_ForceQuery pins the wire contract CubeOps relies on: a
// reconciling/unregistered node must be purgeable with ?force=true, while a
// known-lost node is purged without it.
func TestPurgeNode_ForceQuery(t *testing.T) {
	cases := []struct {
		force     bool
		wantQuery string
	}{
		{true, "true"},
		{false, ""},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("force=%v", tc.force), func(t *testing.T) {
			var gotPath, gotForce string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.EscapedPath()
				gotForce = r.URL.Query().Get("force")
				fmt.Fprint(w, `{"ret":{"ret_code":200}}`)
			}))
			defer srv.Close()

			if _, err := New(srv.URL).PurgeNode(context.Background(), "node/1", tc.force); err != nil {
				t.Fatalf("PurgeNode: %v", err)
			}
			if gotPath != "/internal/v1/nodes/node%2F1/purge" {
				t.Fatalf("path = %q", gotPath)
			}
			if gotForce != tc.wantQuery {
				t.Fatalf("force query = %q, want %q", gotForce, tc.wantQuery)
			}
		})
	}
}

// --- helpers ---

// stringReader is a minimal io.Reader for test responses.
type stringReader struct {
	s string
	i int
}

func (r *stringReader) Read(p []byte) (int, error) {
	if r.i >= len(r.s) {
		return 0, io.EOF
	}
	n := copy(p, r.s[r.i:])
	r.i += n
	return n, nil
}

// errorAs wraps errors.As to avoid importing errors in the test file.
func errorAs(err error, target interface{}) bool {
	// Use type assertion since CMError is in the same package.
	if cmErr, ok := target.(**CMError); ok {
		if e, ok := err.(*CMError); ok {
			*cmErr = e
			return true
		}
	}
	return false
}

// TestClient_FullRetCodeRoundTrip verifies the complete R11 call chain:
// CubeMaster HTTP JSON response → readResponse → *CMError → predicates.
// Each ret_code must survive the full HTTP round-trip as a *CMError with
// the correct RetCode and predicate results, so that writeCMError in the
// handler can map it to 404/409/503 instead of collapsing to 502.
func TestClient_FullRetCodeRoundTrip(t *testing.T) {
	tests := []struct {
		name       string
		retCode    int
		retMsg     string
		isNotFound bool
		isConflict bool
		isPausing  bool
		isResume   bool
		retryAfter int
	}{
		{"not_found_130404", 130404, "sandbox not found", true, false, false, false, 0},
		{"not_found_404", 404, "not found", true, false, false, false, 0},
		{"conflict_130409", 130409, "conflict", false, true, false, false, 0},
		{"conflict_409", 409, "conflict", false, true, false, false, 0},
		{"pausing_130490", 130490, "pausing", false, false, true, false, 2},
		{"resume_failed_130589", 130589, "resume timeout", false, false, false, true, 5},
		{"unknown_130500", 130500, "internal", false, false, false, false, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"ret":{"ret_code":%d,"ret_msg":%q}}`, tt.retCode, tt.retMsg)
			}))
			defer srv.Close()

			client := New(srv.URL)
			_, err := client.GetSandbox(context.Background(), "sb-test", "cubebox")
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			var cmErr *CMError
			if !errorAs(err, &cmErr) {
				t.Fatalf("expected *CMError, got %T: %v", err, err)
			}
			if cmErr.RetCode != tt.retCode {
				t.Errorf("RetCode = %d, want %d", cmErr.RetCode, tt.retCode)
			}
			if cmErr.RetMsg != tt.retMsg {
				t.Errorf("RetMsg = %q, want %q", cmErr.RetMsg, tt.retMsg)
			}
			if cmErr.IsNotFound() != tt.isNotFound {
				t.Errorf("IsNotFound = %v, want %v", cmErr.IsNotFound(), tt.isNotFound)
			}
			if cmErr.IsConflict() != tt.isConflict {
				t.Errorf("IsConflict = %v, want %v", cmErr.IsConflict(), tt.isConflict)
			}
			if cmErr.IsPausing() != tt.isPausing {
				t.Errorf("IsPausing = %v, want %v", cmErr.IsPausing(), tt.isPausing)
			}
			if cmErr.IsResumeFailed() != tt.isResume {
				t.Errorf("IsResumeFailed = %v, want %v", cmErr.IsResumeFailed(), tt.isResume)
			}
			if cmErr.RetryAfter() != tt.retryAfter {
				t.Errorf("RetryAfter = %d, want %d", cmErr.RetryAfter(), tt.retryAfter)
			}
		})
	}
}

// TestCountNodeSandboxes covers the data-shape matrix; unrecognised shapes
// must error (fail-closed), never return a silent zero.
func TestCountNodeSandboxes(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		want    int
		wantErr string // non-empty substring expected when an error is wanted
		isCM    bool   // error must be *CMError
	}{
		// Array shape (v2 contract).
		{"array empty", `{"ret":{"ret_code":0},"data":[]}`, 0, "", false},
		{"array one", `{"ret":{"ret_code":0},"data":[{"id":"sb-1"}]}`, 1, "", false},
		// data missing or null means list did not complete; fail closed.
		{"data key omitted", `{"ret":{"ret_code":200},"size":1,"total":2}`, 0, "data missing or null", false},
		{"null data", `{"ret":{"ret_code":0},"data":null}`, 0, "data missing or null", false},
		// Cubelet list failure: inventory endpoint surfaces non-zero ret_code.
		{"cubelet list failed", `{"ret":{"ret_code":130512,"ret_msg":"list sandbox failed: cubelet unreachable"}}`, 0, "list sandbox failed", true},
		// Business error.
		{"ret_code non-zero", `{"ret":{"ret_code":130404,"ret_msg":"not found"},"data":null}`, 0, "not found", true},
		// Unrecognised shapes must fail closed.
		{"string data", `{"ret":{"ret_code":0},"data":"foo"}`, 0, "unexpected data shape", false},
		{"number data", `{"ret":{"ret_code":0},"data":123}`, 0, "unexpected data shape", false},
		{"object data", `{"ret":{"ret_code":0},"data":{"foo":1}}`, 0, "unexpected data shape", false},
		// Malformed envelope.
		{"malformed envelope", `not json`, 0, "unmarshal envelope", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/cube/sandbox/inventory" {
					t.Errorf("path = %q, want /cube/sandbox/inventory", r.URL.Path)
				}
				if got := r.URL.Query().Get("host_id"); got != "10.0.0.1" {
					t.Errorf("host_id query = %q, want 10.0.0.1", got)
				}
				if got := r.URL.Query().Get("size"); got != "1" {
					t.Errorf("size query = %q, want 1", got)
				}
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()

			got, err := New(srv.URL).CountNodeSandboxes(context.Background(), "10.0.0.1")
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
				}
				if tc.isCM {
					var cmErr *CMError
					if !errorAs(err, &cmErr) {
						t.Fatalf("expected *CMError, got %T: %v", err, err)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("count = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestCountNodeSandboxes_EmptyHostID verifies the argument guard.
func TestCountNodeSandboxes_EmptyHostID(t *testing.T) {
	_, err := New("http://localhost:1").CountNodeSandboxes(context.Background(), "")
	if err == nil || !strings.Contains(err.Error(), "host_id is required") {
		t.Fatalf("expected host_id required error, got: %v", err)
	}
}

// TestCountNodeSandboxes_HTTPError verifies transport/HTTP errors propagate.
func TestCountNodeSandboxes_HTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	_, err := New(srv.URL).CountNodeSandboxes(context.Background(), "10.0.0.1")
	if err == nil {
		t.Fatal("expected error for HTTP 503, got nil")
	}
}
