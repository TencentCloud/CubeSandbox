package cube

import (
	"context"
	"fmt"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	api "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func rejectCallerSuppliedQos(req *types.CreateCubeSandboxReq) error {
	if req == nil {
		return nil
	}
	for _, key := range constants.TemplateManagedQosAnnotationKeys {
		if _, ok := req.Annotations[key]; ok {
			return fmt.Errorf("%s is template-managed and cannot be supplied directly", key)
		}
	}
	return nil
}

func sanitizeTemplateCreateRequest(req *types.CreateCubeSandboxReq) *types.CreateCubeSandboxReq {
	if req == nil {
		return nil
	}
	cloned, err := cloneCreateReq(req)
	if err != nil {
		// Fail closed: omit create_request rather than returning or mutating the live stored request.
		log.G(context.Background()).Errorf("sanitize template create_request: deep clone failed: %v", err)
		return nil
	}
	api.RedactPluginVolumeAnnotations(cloned.Annotations)
	stripTemplateResponseAnnotations(cloned.Annotations)
	for _, container := range cloned.Containers {
		if container == nil {
			continue
		}
		stripTemplateResponseAnnotations(container.Annotations)
		if container.Image != nil {
			container.Image.Token = ""
			stripTemplateResponseAnnotations(container.Image.Annotations)
		}
	}
	redactInjectSecrets(cloned.CubeNetworkConfig)
	return cloned
}

func stripTemplateResponseAnnotations(annotations map[string]string) {
	if annotations == nil {
		return
	}
	for _, key := range constants.TemplateManagedQosAnnotationKeys {
		delete(annotations, key)
	}
	delete(annotations, constants.CubeAnnotationRootfsArtifactToken)
	delete(annotations, constants.CubeAnnotationRootfsArtifactURL)
	delete(annotations, constants.CubeAnnotationRootfsArtifactDirectURL)
	delete(annotations, constants.CubeAnnotationsImageToken)
}

func redactInjectSecrets(cfg *types.CubeNetworkConfig) {
	if cfg == nil {
		return
	}
	for _, rule := range cfg.Rules {
		if rule == nil || rule.Action == nil {
			continue
		}
		for _, inject := range rule.Action.Inject {
			if inject != nil {
				inject.Secret = ""
			}
		}
	}
}
