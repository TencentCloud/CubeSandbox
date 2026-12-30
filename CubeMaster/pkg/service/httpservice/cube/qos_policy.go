package cube

import (
	"fmt"
	"maps"
	"strings"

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
	// Templates and snapshots also back trusted restores. Never redact the
	// stored request in place or return its internal envd annotation.
	cloned := *req
	cloned.Annotations = maps.Clone(req.Annotations)
	for _, key := range constants.TemplateManagedQosAnnotationKeys {
		delete(cloned.Annotations, key)
	}
	delete(cloned.Annotations, constants.CubeAnnotationCreateTimeEnvVars)
	cloned.CredentialRevocationPending = false
	cloned.CreateTimeEnvVars = maps.Clone(req.CreateTimeEnvVars)
	// Revocation can leave a placeholder in the original environment.
	maps.DeleteFunc(cloned.CreateTimeEnvVars, func(_, v string) bool { return strings.HasPrefix(v, "cube_ph_") })
	cloned.CubeNetworkConfig = req.CubeNetworkConfig.DeepCopy()
	if cfg := cloned.CubeNetworkConfig; cfg != nil {
		for _, c := range cfg.Credentials {
			delete(cloned.CreateTimeEnvVars, c.GetName())
		}
		cfg.Credentials = nil
		for _, rule := range cfg.Rules {
			if rule != nil && rule.Action != nil {
				rule.Action.Inject = nil
			}
		}
	}
	return &cloned
}
