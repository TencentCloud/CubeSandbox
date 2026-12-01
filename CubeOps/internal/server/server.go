// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"runtime/debug"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/auth"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/config"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/cubemaster"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/handler"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/logging"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/disposition"
	nmhandler "github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/handler"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/nodemetric"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/opsagent"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/service"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/store"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/warehouse"
	cubelog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/blobstore/gateway"
)

// Server is the CubeOps HTTP server.
type Server struct {
	cfg      *config.Config
	store    *store.Store
	jm       *auth.JWTManager
	httpSrv  *http.Server
	cm       *cubemaster.Client
	nodeSvc  *nodemanagement.Service
	importer *warehouse.Importer
	blobs    warehouse.BlobStore
	cancel   context.CancelFunc

	dispHandler *disposition.Handler
	dispCancel  context.CancelFunc
}

// New creates a new CubeOps server. blobs may be nil; warehouse routes then
// return 501 warehouse_disabled.
func New(cfg *config.Config, s *store.Store, blobs warehouse.BlobStore) *Server {
	jm := auth.NewJWTManager(cfg.JWTSecret, cfg.AccessTTL, cfg.RefreshTTL)
	cm := cubemaster.New(cfg.CubeMasterAddr)
	fetch := warehouse.FetchConfig{
		GitHubRepos: cfg.Warehouse.GitHubRepos,
		CNBRepos:    cfg.Warehouse.CNBRepos,
		GitHubToken: cfg.Warehouse.GitHubToken,
		CNBToken:    cfg.Warehouse.CNBToken,
		Timeout:     cfg.Warehouse.FetchTimeout,
	}
	importer := warehouse.NewImporter(s, blobs, fetch, cfg.Warehouse.WorkDir, cfg.Warehouse.UploadTimeout)
	return &Server{
		cfg:      cfg,
		store:    s,
		jm:       jm,
		cm:       cm,
		importer: importer,
		blobs:    blobs,
	}
}

// Start begins listening for HTTP requests.
func (s *Server) Start() error {
	if err := nodemetric.Init(s.cfg); err != nil {
		return fmt.Errorf("nodemetric init: %w", err)
	}

	nodeCtx, nodeCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer nodeCancel()
	nodeSvc, err := nodemanagement.New(nodeCtx, s.store.DB(), nodemanagement.DefaultDeclaredVersionInfo())
	if err != nil {
		return fmt.Errorf("init node management service: %w", err)
	}
	// Enable sandbox verification on node deletion via CubeMaster.
	nodeSvc.SetSandboxInventoryChecker(nodemanagement.SandboxInventoryChecker(s.cm))
	// Wire the ops-agent push channel when configured; without a port the
	// spec is still persisted and served via pull reconcile.
	if s.cfg.OpsAgent.Port > 0 {
		nodeSvc.SetOpsAgentPusher(opsagent.New(s.cfg.OpsAgent.Port, s.cfg.OpsAgent.PushTimeout))
		logging.G(nodeCtx).Infof("ops-agent push enabled: port=%d", s.cfg.OpsAgent.Port)
	}
	s.nodeSvc = nodeSvc

	s.startDisposition()

	engine := s.buildRouter()

	writeTimeout := s.cfg.Warehouse.UploadTimeout
	if writeTimeout <= 0 {
		writeTimeout = 30 * time.Minute
	}
	impCtx, impCancel := context.WithCancel(context.Background())
	s.cancel = impCancel
	go s.importer.Run(impCtx)

	s.httpSrv = &http.Server{
		Addr:              s.cfg.Bind,
		Handler:           engine,
		ReadHeaderTimeout: 10 * time.Second, // mitigate Slowloris attacks
		WriteTimeout:      writeTimeout,     // blob download / large upload response
		IdleTimeout:       120 * time.Second,
		// ReadTimeout is intentionally NOT set. Go's http.Server.ReadTimeout
		// covers the entire request body read AND cancels the request context
		// when it expires — which would abort long-running handlers like Agent
		// creation (applyOpenclawRuntime can take 25+ seconds). ReadHeaderTimeout
		// alone is sufficient for Slowloris mitigation.
	}

	logging.G(context.Background()).Infof("CubeOps starting on %s", s.cfg.Bind)
	return s.httpSrv.ListenAndServe()
}

// Shutdown gracefully stops the server.
func (s *Server) Shutdown(ctx context.Context) error {
	if s.httpSrv == nil {
		return nil
	}
	logging.G(ctx).Info("CubeOps shutting down")
	if s.dispCancel != nil {
		s.dispCancel()
	}
	if s.cancel != nil {
		s.cancel()
	}
	if s.importer != nil {
		s.importer.ReleaseHeld(ctx)
	}
	return s.httpSrv.Shutdown(ctx)
}

// startDisposition always wires the operator API and the node-delete purge
// hook; disabling the watcher only stops automatic down detection. Operators
// keep mark-down/recover/evacuate/purge and the pre-delete purge when
// node_down_watcher.enabled=false.
func (s *Server) startDisposition() {
	cfg := s.cfg.NodeDownWatcher
	store := disposition.NewStore(s.store.DB())
	svc := disposition.NewService(store, s.nodeSvc, s.cm, cfg)
	s.dispHandler = disposition.NewHandler(svc)
	s.nodeSvc.SetNodeDeleteHook(svc.OnNodeDeleted)
	if !cfg.WatcherEnabled() {
		return
	}

	var prober disposition.Prober
	if s.cfg.OpsAgent.Port > 0 {
		prober = opsagent.New(s.cfg.OpsAgent.Port, s.cfg.OpsAgent.PushTimeout)
	}
	watcher := disposition.NewWatcher(store, s.nodeSvc, prober, s.cm, cfg,
		func(ctx context.Context, fn func(context.Context) error) error {
			return s.store.WithAdvisoryLock(ctx, "cubeops:node-down-watcher", fn)
		})
	ctx, cancel := context.WithCancel(context.Background())
	s.dispCancel = cancel
	go watcher.Run(ctx)
}

// buildRouter configures all routes on a gin engine.
func (s *Server) buildRouter() *gin.Engine {
	// We use gin.New() rather than gin.Default() so we can attach our own
	// cubelog-based access logger and recovery handler. gin.Default() writes
	// to stdout and bypasses any logger the operator has configured.
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.MaxMultipartMemory = 64 << 20
	r.Use(requestLogger())
	r.Use(cubeopsRecovery())

	// Health check (no auth); pings Redis so an outage surfaces as 503.
	r.GET("/health", func(c *gin.Context) {
		if err := nodemetric.Ping(c.Request.Context()); err != nil {
			c.String(http.StatusServiceUnavailable, "redis: %v", err)
			return
		}
		c.String(http.StatusOK, "ok")
	})

	// Wire up service layer + handlers.
	authSvc := service.NewAuthService(s.store, s.jm)
	authH := auth.NewHandler(authSvc)
	clusterH := handler.NewClusterHandler(s.cm).WithNodeService(s.nodeSvc)
	storeH := handler.NewStoreHandler(handler.DefaultRegistryClient())
	configH := handler.NewConfigHandler(s.cfg.Bind, s.cfg.SandboxDomain)
	agenthubH := handler.NewAgentHubHandler(s.store, s.cm)
	// SDK handler gets the AgentHubService so that E2B template/snapshot
	// deletions can reverse-sync AgentHub registrations
	sdkH := handler.NewSDKHandler(s.cm).WithAgentHubService(agenthubH.AgentHubService())

	internalH := nmhandler.NewInternalHandler(s.nodeSvc)
	if s.dispHandler != nil {
		s.dispHandler.Register(r.Group("/internal/v1"))
	}
	agentH := nmhandler.NewAgentHandler(s.nodeSvc)
	quotaH := nmhandler.NewQuotaHandler(s.nodeSvc)
	opsAgentH := nmhandler.NewOpsAgentHandler(s.nodeSvc)

	// Public (no auth) routes — login + refresh.
	public := r.Group("/api/v1")
	authH.RegisterPublic(public)

	// Authenticated routes. The session / logout / change-password endpoints
	// are mounted here, behind the JWT middleware.
	authed := r.Group("/api/v1", auth.Middleware(s.jm))
	authH.RegisterAuthed(authed)

	clusterH.Register(authed)
	if s.dispHandler != nil {
		s.dispHandler.Register(authed)
	}
	configH.Register(authed)
	storeH.Register(authed)
	agenthubH.Register(authed)
	quotaH.Register(authed)

	warehouseH := handler.NewWarehouseHandler(s.store, s.blobs, s.importer, s.nodeSvc, s.cfg.Warehouse.PresignTTL, s.cfg.Warehouse.UploadMaxBytes)
	if a, ok := s.blobs.(*warehouse.Adapter); ok && a.Signer() != nil {
		warehouseH.SetObjectGateway(&gateway.Handler{Store: a.Store, Signer: a.Signer()})
	}
	warehouseH.RegisterAdmin(authed)

	// Internal routes — no auth. These endpoints must not be exposed through
	// nginx or a public Bind address. Callers: CubeMaster, cubeopscli.
	internalH.Register(r.Group("/internal/v1"))

	// Internal routes — no auth. These endpoints must not be exposed through
	// nginx or a public Bind address. Callers: Cubelet (register + heartbeat).
	agentH.Register(r.Group("/internal/v1/node-agent"))

	// Internal routes for node-local ops-agents (pull reconcile). Same
	// no-public-exposure rule as the routes above.
	opsAgentH.Register(r.Group("/internal/v1/ops-agent"))

	// Internal warehouse routes — no auth. Callers: Cubelet (blob download,
	// preinstall claim/ack, inventory report).
	warehouseH.RegisterInternal(r.Group("/internal/warehouse"))

	// SDK routes — mounted at both /api/v1/sdk and /api/v1/sdk/v2 because
	// the WebUI and the E2B-compatible clients hit different prefixes.
	sdkGroup := authed.Group("/sdk")
	sdkH.Register(sdkGroup)
	sdkV2Group := authed.Group("/sdk/v2")
	sdkV2Group.GET("/sandboxes", sdkH.ListSandboxes)
	sdkV2Group.GET("/sandboxes/:id/logs", sdkH.GetSandboxLogs)

	return r
}

// requestLogger emits request traces to the stat log.
//
// Convention: handlers own business RetCode (e.g. CubeMaster ret_code); the
// middleware only falls back to HTTP status when rt.RetCode is still zero so
// business codes aren't clobbered by 404/502.
func requestLogger() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		requestID := requestIDFromHeader(c)
		caller := callerFromHeader(c)
		// Only /health is a routed liveness endpoint; treating the unrouted
		// /ready as a probe would silently drop its 404 from the logs.
		isProbe := c.Request.URL.Path == "/health"
		if isProbe {
			caller = "probe"
		}
		rt := &cubelog.RequestTrace{
			RequestID:      requestID,
			Action:         c.Request.Method,
			Caller:         caller,
			Callee:         "cubeops",
			CallerIP:       c.ClientIP(),
			CalleeAction:   c.Request.URL.Path,
			CalleeEndpoint: c.Request.Host,
			Timestamp:      start,
		}
		ctx := cubelog.WithRequestTrace(c.Request.Context(), rt)
		ctx = logging.WithLogger(ctx, cubelog.WithContext(ctx))
		c.Request = c.Request.WithContext(ctx)
		c.Header("X-RequestID", requestID)

		defer func() {
			rt.Cost = time.Since(start)
			if isProbe {
				return
			}
			// Only fall back to HTTP status when the handler did not set a
			// business RetCode. This preserves CubeMaster ret_code in -stat.
			if rt.RetCode == 0 {
				rt.RetCode = int64(c.Writer.Status())
			}
			cubelog.Trace(rt)
		}()
		c.Next()
	}
}

// traceFieldPattern is the allowed charset for inbound X-RequestID and
// X-Caller values. Anything outside it falls back to a safe default.
var traceFieldPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// cubeopsRecovery logs panics through cubelog with the inbound RequestID.
// Must be registered after requestLogger. Mirrors gin.Recovery's write guard.
func cubeopsRecovery() gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if r := recover(); r != nil {
				stack := debug.Stack()
				logging.G(c.Request.Context()).Errorf(
					"panic recovered: err=%q\n%s", r, stack)
				if !c.Writer.Written() {
					c.AbortWithStatus(http.StatusInternalServerError)
				}
			}
		}()
		c.Next()
	}
}

func requestIDFromHeader(c *gin.Context) string {
	for _, h := range []string{"X-RequestID", "X-Request-ID"} {
		v := strings.TrimSpace(c.GetHeader(h))
		if v != "" && len(v) <= 128 && traceFieldPattern.MatchString(v) {
			return v
		}
	}
	return uuid.NewString()
}

func callerFromHeader(c *gin.Context) string {
	if caller := strings.TrimSpace(c.GetHeader("X-Caller")); caller != "" &&
		len(caller) <= 128 && traceFieldPattern.MatchString(caller) {
		return caller
	}
	return "cubeops-client"
}
