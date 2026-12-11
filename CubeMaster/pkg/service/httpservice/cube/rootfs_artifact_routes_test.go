// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"strings"
	"testing"
)

// TestCubeRoutesRootfsArtifactManifestAndObjectAreProxied guards the Master
// side of the layered EROFS download path: CubeTemplateCenter serves the
// manifest and object bytes, so CubeMaster must forward both verbs for both
// routes to TC exactly like the existing ext4 artifact download, never
// serving them locally.
func TestCubeRoutesRootfsArtifactManifestAndObjectAreProxied(t *testing.T) {
	r := newRouteInspectEngine(t, RegisterCubeRoutes)

	proxiedRoutes := []string{
		"GET /cube/template/artifact/manifest",
		"HEAD /cube/template/artifact/manifest",
		"GET /cube/template/artifact/object",
		"HEAD /cube/template/artifact/object",
	}
	for _, route := range proxiedRoutes {
		method, path, _ := strings.Cut(route, " ")
		got := routeHandlerName(r, method, path)
		if got == "" {
			t.Errorf("%s: route not registered on CubeMaster", route)
			continue
		}
		if !strings.Contains(got, "proxyToTemplateCenter") {
			t.Errorf("%s: handler = %s, want proxyToTemplateCenter", route, got)
		}
	}
}

// The actions must resolve to the documented paths, not just whatever the
// const currently says, since Cubelet's rewriteDownloadHost and
// the manifest URL CubeMaster persists both hardcode this shape.
func TestTemplateArtifactManifestAndObjectActionPaths(t *testing.T) {
	if TemplateArtifactManifestAction != "/template/artifact/manifest" {
		t.Fatalf("TemplateArtifactManifestAction = %q, want /template/artifact/manifest", TemplateArtifactManifestAction)
	}
	if TemplateArtifactObjectAction != "/template/artifact/object" {
		t.Fatalf("TemplateArtifactObjectAction = %q, want /template/artifact/object", TemplateArtifactObjectAction)
	}
}
