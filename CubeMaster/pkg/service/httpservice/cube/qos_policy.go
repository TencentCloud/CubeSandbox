package cube

import (
	"encoding/json"
	"fmt"
	"net/url"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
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
	cloned, err := cloneCreateRequestForResponse(req)
	if err != nil {
		// Fail closed: never mutate or return the live stored request.
		return &types.CreateCubeSandboxReq{}
	}
	if cloned.Annotations != nil {
		cloned.Annotations = copyStringMap(cloned.Annotations)
		stripTemplateResponseAnnotations(cloned.Annotations)
	}
	for _, container := range cloned.Containers {
		if container == nil {
			continue
		}
		if container.Annotations != nil {
			container.Annotations = copyStringMap(container.Annotations)
			stripTemplateResponseAnnotations(container.Annotations)
		}
		if container.Image != nil {
			container.Image.Token = ""
			if container.Image.Annotations != nil {
				container.Image.Annotations = copyStringMap(container.Image.Annotations)
				stripTemplateResponseAnnotations(container.Image.Annotations)
			}
		}
	}
	if cloned.CubeNetworkConfig != nil {
		cloned.CubeNetworkConfig = cloned.CubeNetworkConfig.DeepCopy()
		redactInjectSecrets(cloned.CubeNetworkConfig)
	}
	return cloned
}

func cloneCreateRequestForResponse(req *types.CreateCubeSandboxReq) (*types.CreateCubeSandboxReq, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	out := &types.CreateCubeSandboxReq{}
	if err := json.Unmarshal(payload, out); err != nil {
		return nil, err
	}
	return out, nil
}

func copyStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func stripTemplateResponseAnnotations(annotations map[string]string) {
	if annotations == nil {
		return
	}
	for _, key := range constants.TemplateManagedQosAnnotationKeys {
		delete(annotations, key)
	}
	delete(annotations, constants.CubeAnnotationRootfsArtifactToken)
	delete(annotations, constants.CubeAnnotationRootfsArtifactDirectURL)
	delete(annotations, constants.CubeAnnotationsImageToken)
	if raw, ok := annotations[constants.CubeAnnotationRootfsArtifactURL]; ok {
		annotations[constants.CubeAnnotationRootfsArtifactURL] = stripURLToken(raw)
	}
}

func stripURLToken(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	q := u.Query()
	q.Del("token")
	u.RawQuery = q.Encode()
	return u.String()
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
