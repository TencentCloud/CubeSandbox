// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package httpservice

import (
	"net/http"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/httpservice/cube"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/rootfsdownload"
)

// TestRegisterRoutesServesRootfsDownloads checks that TC mounts the layered
// EROFS manifest and object endpoints CubeMaster forwards, next to the shared
// template routes, without a duplicate registration (gin panics on one).
func TestRegisterRoutesServesRootfsDownloads(t *testing.T) {
	// The paths must be exactly the ones CubeMaster forwards here.
	if rootfsdownload.ManifestPath != cube.TemplateArtifactManifestAction || rootfsdownload.ObjectPath != cube.TemplateArtifactObjectAction {
		t.Fatalf("download paths %s, %s differ from the forwarded %s, %s", rootfsdownload.ManifestPath, rootfsdownload.ObjectPath,
			cube.TemplateArtifactManifestAction, cube.TemplateArtifactObjectAction)
	}
	s := &internalHttp{engine: newEngine()}
	s.registerRoutes()

	have := map[string]bool{}
	for _, r := range s.engine.Routes() {
		have[r.Method+" "+r.Path] = true
	}
	for _, path := range []string{rootfsdownload.ManifestPath, rootfsdownload.ObjectPath} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			if route := method + " " + cube.CubeURI() + path; !have[route] {
				t.Errorf("route %s is not registered", route)
			}
		}
	}
}
