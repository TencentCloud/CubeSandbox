// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package telemetry

import (
	"context"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracedRoutes = map[string]bool{
	"DELETE /cube/sandbox":                    true,
	"DELETE /cube/sandbox/:sandbox_id":        true,
	"POST /cube/sandbox":                      true,
	"POST /cube/sandbox/commit":               true,
	"POST /cube/sandbox/rollback":             true,
	"POST /cube/sandbox/:sandbox_id/rollback": true,
	"POST /cube/snapshot":                     true,
	"POST /cube/template/from-image":          true,
	"POST /cube/sandbox/update":               true,
}

func GinMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !tracedRoutes[c.Request.Method+" "+c.FullPath()] {
			c.Next()
			return
		}

		ctx := ExtractHTTP(c.Request.Context(), c.Request.Header)
		name := strings.TrimSpace(c.Request.Method + " " + c.FullPath())
		ctx, span := Start(ctx, name, trace.WithSpanKind(trace.SpanKindServer))
		defer span.End()
		c.Request = c.Request.WithContext(ctx)

		c.Next()

		status := c.Writer.Status()
		span.SetAttributes(attribute.Int("http.response.status_code", status))
		if status >= http.StatusInternalServerError {
			span.SetStatus(codes.Error, "")
		}
	}
}

type idleDeferralKey struct{}

// MarkIdleDeferred is scoped to the synchronous idle candidate handler.
// Only expected retries may suppress a 503 error on the HTTP span.
func MarkIdleDeferred(ctx context.Context) {
	if deferred, ok := ctx.Value(idleDeferralKey{}).(*bool); ok {
		*deferred = true
	}
}

func IdleCandidateMiddleware(c *gin.Context) {
	ctx := ExtractHTTP(c.Request.Context(), c.Request.Header)
	ctx, span := Start(ctx, c.Request.Method+" "+c.FullPath(), trace.WithSpanKind(trace.SpanKindServer))
	var deferred bool
	c.Request = c.Request.WithContext(context.WithValue(ctx, idleDeferralKey{}, &deferred))
	defer span.End()
	defer func() {
		if r := recover(); r != nil {
			span.SetStatus(codes.Error, "idle handler panic")
			panic(r)
		}
		status := c.Writer.Status()
		span.SetAttributes(attribute.Int("http.response.status_code", status))
		if status >= http.StatusInternalServerError && !(status == http.StatusServiceUnavailable && deferred) {
			span.SetStatus(codes.Error, "")
		}
	}()
	c.Next()
}
