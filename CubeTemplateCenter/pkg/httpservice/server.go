// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package httpservice exposes the template center HTTP API.
//
// TC always serves /health, /metrics, the internal build-submission endpoint,
// and the public /cube/template* control plane: CubeMaster reverse-proxies
// every /cube/template/* request straight to TC (see
// CubeMaster/pkg/service/httpservice/cube/template_proxy.go), so TC must have
// these routes mounted for that proxying to work. See registerRoutes.
package httpservice

import (
	"context"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/recov"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/cube"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/middleware"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/api"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/build"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/rootfsdownload"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/tcconfig"
	CubeLog "github.com/tencentcloud/CubeSandbox/cubelog"
)

// Server wraps the internal HTTP server (gin engine + timeouts).
type Server struct {
	InternalHttpServer *internalHttp
}

// New constructs the template center HTTP server.
func New(ctx context.Context, cfg *config.Config) (*Server, error) {
	if cfg == nil || cfg.Common == nil {
		return nil, errors.New("config is nil")
	}
	s := &Server{}
	var err error
	s.InternalHttpServer, err = NewInternalHttp(ctx, cfg)
	if err != nil {
		return nil, err
	}

	config.AppendConfigWatcher(s)
	return s, nil
}

type internalHttp struct {
	*http.Server
	engine *gin.Engine
}

// newEngine builds the gin engine. Identical to CubeMaster/pkg/server/server.go
// — kept as a copy so TC does not need to import CubeMaster's server package
// (which would register CubeMaster-only routes).
func newEngine() *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	engine := gin.New()
	engine.RedirectTrailingSlash = false
	engine.HandleMethodNotAllowed = true
	engine.NoRoute(func(c *gin.Context) {
		http.NotFound(c.Writer, c.Request)
	})
	engine.NoMethod(func(c *gin.Context) {
		c.AbortWithStatus(http.StatusMethodNotAllowed)
	})
	return engine
}

// NewInternalHttp constructs the internal HTTP server with timeouts from cfg.
func NewInternalHttp(ctx context.Context, cfg *config.Config) (*internalHttp, error) {
	if cfg == nil || cfg.Common == nil {
		return nil, errors.New("config is nil")
	}

	engine := newEngine()
	s := &internalHttp{
		Server: &http.Server{
			Addr:         net.JoinHostPort(cfg.Common.HttpBind, strconv.Itoa(cfg.Common.HttpPort)),
			ReadTimeout:  time.Second * time.Duration(cfg.Common.ReadTimeout),
			WriteTimeout: time.Second * time.Duration(cfg.Common.WriteTimeout),
			IdleTimeout:  time.Second * time.Duration(cfg.Common.IdleTimeout),
			Handler:      engine,
		},
		engine: engine,
	}

	s.registerRoutes()
	return s, nil
}

// registerRoutes mounts the middleware and the TC-owned routes.
//
// Always mounted:
//   - GET  /health              probe
//   - GET  /metrics             prometheus
//   - POST /tc/api/v1/build     build submission from CubeMaster
//   - the public template control-plane routes (/cube/template*), because
//     CubeMaster reverse-proxies /cube/template/* straight to TC's HTTP
//     address -- without these routes mounted here every proxied request
//     would 404.
//
// The ext4 artifact download endpoint stays on CubeMaster: Cubelet pulls ext4
// files from CubeMaster, which shares TC's artifact directory (one CBS disk /
// PVC). See docs/dev/templatecenter-design.md §9.7. Layered EROFS artifacts
// are served here (manifest and objects, see pkg/rootfsdownload); CubeMaster
// forwards those requests.
func (s *internalHttp) registerRoutes() {
	// The internal service-to-service API sits OUTSIDE GinRequestMiddleware:
	// that middleware's checkAuth rejects unauthenticated calls with an HTTP
	// 200 business error and never reaches the shared-token gate, and
	// CubeMaster's tcclient treats StatusCode == 200 as success — with
	// AuthConf.Enable on, every auth rejection would look like an accepted
	// build/delete. The shared-token middleware (RegisterInternalRoutes) is
	// the only gate on these routes; gin.Recovery replaces the panic handling
	// GinRequestMiddleware provided.
	internal := s.engine.Group("", gin.Recovery())
	api.RegisterInternalRoutes(internal)

	root := s.engine.Group("")
	root.Use(middleware.GinRequestMiddleware())
	root.GET("/metrics", gin.WrapH(promhttp.Handler()))
	root.GET("/health", s.healthHandler)

	cubeGroup := root.Group(cube.CubeURI())
	cube.RegisterTemplateRoutes(cubeGroup)
	// Layered EROFS rootfs manifest and object downloads. CubeMaster
	// forwards these paths here; it registers no handler of its own for them.
	rootfsdownload.New(templatecenter.GetDB, artifactObjectStore, tcconfig.ArtifactDirectDownloadDisabled).Register(cubeGroup)
}

// artifactObjectStore returns the artifact object store the rootfs download
// endpoints read, or nil when none is configured.
func artifactObjectStore() rootfsdownload.ObjectStore {
	client, ok := build.SharedS3Client()
	if !ok || client == nil {
		return nil
	}
	return client
}

// healthHandler implements the readiness probe.
//
// Readiness requires the store and node view needed by TC's read-only
// template info/list handlers. Artifact distribution runs only in CubeMaster.
func (s *internalHttp) healthHandler(c *gin.Context) {
	storeReady := templatecenter.IsReady()
	nodeReady := nodemeta.Ready()
	checks := gin.H{"templatecenter_store": storeReady, "nodemeta": nodeReady}
	ready := storeReady && nodeReady

	if ready {
		c.JSON(http.StatusOK, gin.H{
			"status": "ok",
			"checks": checks,
		})
		return
	}

	c.JSON(http.StatusServiceUnavailable, gin.H{
		"status": "not_ready",
		"checks": checks,
	})
}

func (s *internalHttp) Start() error {
	if err := s.ListenAndServe(); err != nil {
		if err == http.ErrServerClosed {
			return nil
		}
		return errors.WithStack(err)
	}
	return nil
}

// Run starts the HTTP server in a goroutine.
func (s *Server) Run() {
	if s.InternalHttpServer != nil {
		go func() {
			if err := s.InternalHttpServer.Start(); err != nil {
				CubeLog.Errorf("templatecenter ListenAndServe:%v", err)
			}
		}()
	}
}

// OnEvent handles config change notifications (log level updates).
func (s *Server) OnEvent(cfg *config.Config) {
	log.OnChangeConf(cfg.Log)
}

// Stop gracefully shuts down the HTTP server.
func (s *Server) Stop() {
	ppid := os.Getpid()
	CubeLog.Errorf("templatecenter stopped gracefully begin, pid %v", ppid)
	wg := sync.WaitGroup{}
	recov.GoWithWaitGroup(&wg, func() {
		if s.InternalHttpServer != nil {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if err := s.InternalHttpServer.Shutdown(ctx); err != nil {
				CubeLog.Fatal("templatecenter InternalHttp Shutdown:", err)
			}
			select {
			case <-ctx.Done():
				CubeLog.Error("templatecenter InternalHttp Shutdown timeout")
			default:
				CubeLog.Error("templatecenter InternalHttp Shutdown succ")
			}
		}
	})
	wg.Wait()
}
