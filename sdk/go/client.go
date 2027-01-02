// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubesandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

type ClientOption func(*Client)

// WithHTTPClient injects an HTTP client for SDK requests. It is primarily
// useful in tests or when the caller owns transport configuration. If the
// injected client is shared elsewhere, Client.Close also closes that client's
// idle connections.
func WithHTTPClient(httpClient *http.Client) ClientOption {
	return func(c *Client) {
		if httpClient == nil {
			return
		}
		c.controlHTTP = httpClient
		c.dataHTTP = httpClient
	}
}

type Client struct {
	config      Config
	controlHTTP *http.Client
	dataHTTP    *http.Client
}

func NewClient(config Config, opts ...ClientOption) *Client {
	config = normalizeConfig(config)
	client := &Client{
		config:      config,
		controlHTTP: newControlHTTPClient(config),
		dataHTTP:    newDataHTTPClient(config),
	}
	for _, opt := range opts {
		opt(client)
	}
	return client
}

// Close releases idle HTTP connections used by this client. It does not pause
// or kill any remote sandboxes.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	if c.controlHTTP != nil {
		c.controlHTTP.CloseIdleConnections()
	}
	if c.dataHTTP != nil && c.dataHTTP != c.controlHTTP {
		c.dataHTTP.CloseIdleConnections()
	}
	return nil
}

func (c *Client) Create(ctx context.Context, opts CreateOptions) (*Sandbox, error) {
	if opts.IdempotencyKey != "" {
		if !validCreateKey(opts.IdempotencyKey) {
			return nil, fmt.Errorf("IdempotencyKey must contain 1 to 255 lowercase ASCII letters, digits or hyphens")
		}
		if opts.MCP != nil || opts.Extra["mcp"] != nil {
			return nil, fmt.Errorf("IdempotencyKey cannot be combined with MCP gateway setup")
		}
	}
	payload, err := c.createPayload(opts)
	if err != nil {
		return nil, err
	}

	// A templateID in Extra is an explicit choice: it is sent verbatim, without
	// the MCP template fallback.
	var templates []string
	if _, extraTemplate := opts.Extra["templateID"]; !extraTemplate && opts.TemplateID == "" && opts.MCP != nil {
		templates = []string{c.config.MCPTemplateID}
		if c.config.TemplateID != "" && c.config.TemplateID != c.config.MCPTemplateID {
			templates = append(templates, c.config.TemplateID)
		}
	}
	var sandbox Sandbox
	if opts.IdempotencyKey != "" {
		req, err := c.newRequest(ctx, http.MethodPost, "/sandboxes", payload)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Idempotency-Key", opts.IdempotencyKey)
		// An old CubeAPI can ignore the key. Disable net/http's implicit
		// replay of keyed POST bodies after connection failure.
		req.GetBody = nil
		client := *c.controlHTTP
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		if err := doJSONRequest(&client, req, &sandbox, http.StatusOK, http.StatusCreated); err != nil {
			return nil, err
		}
	} else if len(templates) == 0 {
		err = c.doJSON(ctx, http.MethodPost, "/sandboxes", payload, &sandbox, http.StatusOK, http.StatusCreated)
	}
	for i, templateID := range templates {
		payload["templateID"] = templateID
		err = c.doJSON(ctx, http.MethodPost, "/sandboxes", payload, &sandbox, http.StatusOK, http.StatusCreated)
		if err == nil || !errors.Is(err, ErrTemplateNotFound) {
			break
		}
		if i == len(templates)-1 {
			err = &APIError{
				StatusCode: http.StatusNotFound,
				Kind:       apiErrorKindTemplateNotFound,
				Message: fmt.Sprintf("no template for mcp: tried %q. Build a template that provides mcp-gateway "+
					"(see docs/guide/mcp-gateway.md), then set TemplateID or CUBE_MCP_TEMPLATE_ID", templates),
			}
		}
	}
	if err != nil {
		return nil, err
	}
	c.attachSandbox(&sandbox)
	if opts.MCP != nil {
		if err := sandbox.startMCPGateway(ctx, opts.MCP); err != nil {
			killCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.config.RequestTimeout)
			defer cancel()
			_ = sandbox.Kill(killCtx)
			return nil, err
		}
	}
	return &sandbox, nil
}

func validCreateKey(key string) bool {
	if len(key) == 0 || len(key) > 255 {
		return false
	}
	for i := 0; i < len(key); i++ {
		ch := key[i]
		if (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') && ch != '-' {
			return false
		}
	}
	return true
}

func (c *Client) Connect(ctx context.Context, sandboxID string, opts ...ConnectOptions) (*Sandbox, error) {
	if len(opts) > 1 {
		return nil, errors.New("at most one ConnectOptions value is allowed")
	}
	// Do not fabricate a timeout on connect: with no caller-provided value we
	// omit the field entirely and let the server keep its own timeout policy.
	payload := map[string]any{}
	if len(opts) == 1 {
		opt := opts[0]
		if opt.Timeout != nil {
			payload["timeout"] = timeoutPayloadSeconds(*opt.Timeout)
		}
		if len(opt.DistributionScope) > 0 {
			payload["distributionScope"] = opt.DistributionScope
		}
	}
	var sandbox Sandbox
	if err := c.doJSON(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(sandboxID)+"/connect", payload, &sandbox, http.StatusOK); err != nil {
		return nil, err
	}
	c.attachSandbox(&sandbox)
	return &sandbox, nil
}

func (c *Client) List(ctx context.Context) ([]SandboxInfo, error) {
	var sandboxes []SandboxInfo
	if err := c.doJSON(ctx, http.MethodGet, "/sandboxes", nil, &sandboxes, http.StatusOK); err != nil {
		return nil, err
	}
	return sandboxes, nil
}

// ListV2 lists sandboxes in the E2B view through the v2 endpoint.
//
// It returns running and paused sandboxes; `unknown` (exited, still creating)
// is omitted unless the server is asked for it, which this method does not do.
// Use List for the Cube-native view that includes `unknown`.
//
// `GET /v2/sandboxes` answers one page at a time (`limit`, 100 by default) and
// reports the next page's position in the `x-next-token` response header. This
// follows that cursor until it is absent, so the result is every matching
// sandbox rather than only the first page.
func (c *Client) ListV2(ctx context.Context) ([]SandboxInfo, error) {
	collected := make([]SandboxInfo, 0)
	// `nextToken` is the query parameter the endpoint declares; the first
	// request carries none, which is what fetches page one.
	nextToken := ""
	for {
		path := "/v2/sandboxes"
		if nextToken != "" {
			path += "?nextToken=" + url.QueryEscape(nextToken)
		}
		req, err := c.newRequest(ctx, http.MethodGet, path, nil)
		if err != nil {
			return nil, err
		}
		resp, err := c.controlHTTP.Do(req)
		if err != nil {
			return nil, err
		}

		var page []SandboxInfo
		// Status first: an error body is not the array this decodes.
		if !statusOK(resp.StatusCode, []int{http.StatusOK}) {
			err := apiErrorFromResponse(resp)
			resp.Body.Close()
			return nil, err
		}
		decErr := json.NewDecoder(resp.Body).Decode(&page)
		closeErr := resp.Body.Close()
		if decErr != nil {
			return nil, decErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		collected = append(collected, page...)

		// Absent (or blank) header means the last page has been returned.
		next := resp.Header.Get("x-next-token")
		if next == "" {
			return collected, nil
		}
		// The cursor this page was fetched with coming back again would
		// refetch the same page forever.
		if next == nextToken {
			return nil, &APIError{Message: "server repeated a listing next token", Kind: apiErrorKindAPI}
		}
		nextToken = next
	}
}

func (c *Client) Health(ctx context.Context) (map[string]any, error) {
	var health map[string]any
	if err := c.doJSON(ctx, http.MethodGet, "/health", nil, &health, http.StatusOK); err != nil {
		return nil, err
	}
	return health, nil
}

func (c *Client) createPayload(opts CreateOptions) (map[string]any, error) {
	templateID := opts.TemplateID
	if templateID == "" && opts.MCP != nil {
		templateID = c.config.MCPTemplateID
	}
	if templateID == "" {
		templateID = c.config.TemplateID
	}
	if templateID == "" {
		return nil, fmt.Errorf("template is required. Set CUBE_TEMPLATE_ID or pass TemplateID")
	}

	payload := map[string]any{
		"templateID": templateID,
	}
	// Omitted when nil; see docs/guide/lifecycle.md.
	if opts.Timeout != nil {
		payload["timeout"] = timeoutPayloadSeconds(*opts.Timeout)
	}
	if len(opts.EnvVars) > 0 {
		payload["envVars"] = opts.EnvVars
	}
	if len(opts.Metadata) > 0 {
		payload["metadata"] = opts.Metadata
	}
	internetAccessDisabled := opts.AllowInternetAccess != nil && !*opts.AllowInternetAccess
	if internetAccessDisabled {
		// The create body takes this field in snake_case (CubeAPI and the E2B
		// wire format read allow_internet_access; the camelCase key is
		// ignored there). The network body of UpdateNetwork is different: it
		// takes allowInternetAccess.
		payload["allow_internet_access"] = false
	}

	network, err := buildNetworkPayload(opts.Network, internetAccessDisabled)
	if err != nil {
		return nil, err
	}
	if len(network) > 0 {
		payload["network"] = network
	}

	if len(opts.VolumeMounts) > 0 {
		if err := validateVolumeMounts(opts.VolumeMounts); err != nil {
			return nil, err
		}
		payload["volumeMounts"] = opts.VolumeMounts
	}

	if opts.MCP != nil {
		payload["mcp"] = opts.MCP
	}
	if opts.CPU != nil {
		payload["cpu"] = *opts.CPU
	}
	if opts.Memory != nil {
		payload["memory"] = *opts.Memory
	}
	if opts.RootfsSize != "" {
		rootfsSize := strings.TrimSpace(opts.RootfsSize)
		if rootfsSize == "" {
			return nil, fmt.Errorf("cubesandbox: rootfsSize must not be empty")
		}
		payload["rootfsSize"] = rootfsSize
	}

	for key, value := range opts.Extra {
		payload[key] = value
	}

	return payload, nil
}

func (c *Client) attachSandbox(sandbox *Sandbox) {
	sandbox.client = c
	if sandbox.Domain == "" {
		sandbox.Domain = c.config.SandboxDomain
	}
}

func (c *Client) doJSON(ctx context.Context, method, path string, body any, out any, okStatuses ...int) error {
	return c.doJSONWith(c.controlHTTP, ctx, method, path, body, out, okStatuses...)
}

// doJSONWith is doJSON on an explicit client; Fork uses a client without the
// overall timeout so its long deadline is governed by ctx alone.
func (c *Client) doJSONWith(httpClient *http.Client, ctx context.Context, method, path string, body any, out any, okStatuses ...int) error {
	req, err := c.newRequest(ctx, method, path, body)
	if err != nil {
		return err
	}

	return doJSONRequest(httpClient, req, out, okStatuses...)
}

func doJSONRequest(httpClient *http.Client, req *http.Request, out any, okStatuses ...int) error {
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if !statusOK(resp.StatusCode, okStatuses) {
		return apiErrorFromResponse(resp)
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return err
	}
	return nil
}

func (c *Client) newRequest(ctx context.Context, method, path string, body any) (*http.Request, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.config.APIURL+path, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.config.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.config.APIKey)
	}
	return req, nil
}

func statusOK(statusCode int, okStatuses []int) bool {
	for _, ok := range okStatuses {
		if statusCode == ok {
			return true
		}
	}
	return false
}
