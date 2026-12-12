// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package server provides the server implementation for the CubeMaster.
package server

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
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/cube"
	inner "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/inner"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/middleware"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/notify"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/internalauth"
)

type Server struct {
	InternalHttpServer *internalHttp
}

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

// newEngine builds the gin engine with the routing-level policies that must be
// shared between production (NewInternalHttp) and tests. It deliberately keeps
// the request middleware OFF the engine itself so that NoRoute / NoMethod stay
// bare — gorilla/mux does not run router middleware on unmatched or
// method-mismatch requests (MatchErr != nil), so neither must gin here (in
// particular, checkAuth must not run on probes / mistyped URLs).
func newEngine() *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	engine := gin.New()
	engine.RedirectTrailingSlash = false
	engine.HandleMethodNotAllowed = true
	// Mux parity: unmatched path → plain HTTP 404, no middleware (no auth).
	engine.NoRoute(func(c *gin.Context) {
		http.NotFound(c.Writer, c.Request)
	})
	// Mux parity: method-mismatch → HTTP 405 (empty body, Allow header), no
	// middleware. gorilla/mux returns 405 via methodNotAllowedHandler() when
	// match.MatchErr == ErrMethodMismatch.
	engine.NoMethod(func(c *gin.Context) {
		c.AbortWithStatus(http.StatusMethodNotAllowed)
	})
	return engine
}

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

// registerRoutes mounts the request middleware (logging / auth / recovery /
// trace) on a root group so it runs for every matched route — mirroring the
// previous gorilla/mux router-level middleware — while leaving the engine-level
// NoRoute / NoMethod handlers bare.
func (s *internalHttp) registerRoutes() {
	// The internal template callback (TC -> Master build status) sits OUTSIDE
	// GinRequestMiddleware: when AuthConf.Enable is on, checkAuth would reject
	// the unsigned callback with an HTTP-200 business error, and TC's reporter
	// treats StatusCode == 200 as success — the shared-token gate in the
	// handler would never run. gin.Recovery keeps panic handling; the token
	// gate is the only auth on these routes (same shape as TC's internal API).
	internal := s.engine.Group("", gin.Recovery())
	cube.RegisterInternalTemplateRoutes(internal)

	nodeVerifier := internalauth.FromEnv(internalauth.EnvNodeToken)
	controlPlaneVerifier := internalauth.FromEnv(internalauth.EnvControlPlaneToken)

	cube.RegisterInternalSandboxRoutes(
		internal.Group("/internal/v1", middleware.BearerAuth(nodeVerifier, nil)),
		internal.Group("/internal/v1", middleware.BearerAuth(controlPlaneVerifier, nil)),
	)

	root := s.engine.Group("")
	root.Use(telemetry.GinMiddleware(), middleware.GinRequestMiddleware())
	root.GET("/metrics", gin.WrapH(promhttp.Handler()))

	notify.RegisterNotifyRoutes(root.Group(notify.NotifyURI(), middleware.BearerAuth(controlPlaneVerifier, isNotifyHealthRoute)))
	cube.RegisterCARoutes(root.Group(cube.CubeURI(), middleware.BearerAuth(nodeVerifier, nil)))
	cube.RegisterCubeRoutes(root.Group(cube.CubeURI(), middleware.BearerAuth(controlPlaneVerifier, cube.IsDownloadRoute)))
	inner.RegisterInnerRoutes(root.Group(inner.InnerURI(), middleware.BearerAuth(controlPlaneVerifier, nil)))
}

func isNotifyHealthRoute(r *http.Request) bool {
	return r.Method == http.MethodGet && r.URL.Path == notify.NotifyURI()+notify.HealthCheckAction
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

func (s *Server) Run() {
	if s.InternalHttpServer != nil {
		go func() {
			if err := s.InternalHttpServer.Start(); err != nil {
				CubeLog.Errorf("ListenAndServe:%v", err)
			}
		}()
	}
}

func (s *Server) OnEvent(config *config.Config) {
	log.OnChangeConf(config.Log)
}

func (s *Server) Stop() {
	ppid := os.Getpid()
	CubeLog.Errorf("server stopped gracefully begin, pid %v", ppid)
	wg := sync.WaitGroup{}
	recov.GoWithWaitGroup(&wg, func() {
		if s.InternalHttpServer != nil {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if err := s.InternalHttpServer.Shutdown(ctx); err != nil {
				CubeLog.Fatal("InternalHttp Shutdown:", err)
			}
			select {
			case <-ctx.Done():
				CubeLog.Error("InternalHttp Shutdown timeout")
			default:
				CubeLog.Error("InternalHttp Shutdown succ")
			}
		}
	})
	wg.Wait()
}
