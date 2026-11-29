// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"gorm.io/gorm/clause"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

const (
	defaultTinyVMTemplateCPU   = "500m"
	defaultTinyVMTemplateMemMB = 256
)

// TinyVMTemplateSpec registers a CubeSandbox template that names a Sandswap
// template already imported on the nodes. There is no build step and no
// snapshot replica: the definition is metadata, and each sandbox created from
// it gets a SandFS on the Sandswap install of its node.
type TinyVMTemplateSpec struct {
	TemplateID       string
	SandswapTemplate string
	DisplayName      string
	CPU              string
	MemoryMB         int64
}

// RegisterTinyVMTemplate writes (or rewrites) the template definition. It is
// idempotent so a deployment can call it on every rollout.
func RegisterTinyVMTemplate(ctx context.Context, spec TinyVMTemplateSpec) (*TemplateInfo, error) {
	if !isReady() {
		return nil, ErrTemplateStoreNotInitialized
	}
	templateID := strings.TrimSpace(spec.TemplateID)
	sandswapRef := strings.TrimSpace(spec.SandswapTemplate)
	if templateID == "" {
		return nil, fmt.Errorf("%w: template_id is required", ErrTinyVMTemplateInvalid)
	}
	if sandswapRef == "" {
		return nil, fmt.Errorf("%w: sandswap_template is required", ErrTinyVMTemplateInvalid)
	}
	if _, _, ok := strings.Cut(sandswapRef, ":"); !ok {
		return nil, fmt.Errorf("%w: sandswap_template must be name:version, got %q", ErrTinyVMTemplateInvalid, sandswapRef)
	}
	cpu := strings.TrimSpace(spec.CPU)
	if cpu == "" {
		cpu = defaultTinyVMTemplateCPU
	}
	if _, err := resource.ParseQuantity(cpu); err != nil {
		return nil, fmt.Errorf("%w: cpu %q: %v", ErrTinyVMTemplateInvalid, cpu, err)
	}
	memMB := spec.MemoryMB
	if memMB <= 0 {
		memMB = defaultTinyVMTemplateMemMB
	}

	// The stored request is what the create path merges into every sandbox:
	// it names the runtime and carries the Sandswap template ref. The
	// container is metadata only (resources feed scheduling); Cubelet never
	// starts it.
	createReq := &sandboxtypes.CreateCubeSandboxReq{
		Request:        &sandboxtypes.Request{RequestID: "tinyvm-template-" + templateID},
		InstanceType:   cubeboxv1.InstanceType_cubebox.String(),
		RuntimeHandler: constants.RuntimeHandlerTinyVM,
		Annotations: map[string]string{
			constants.AnnotationTinyVMSandswapTemplate:    sandswapRef,
			constants.CubeAnnotationAppSnapshotTemplateID: templateID,
		},
		Containers: []*sandboxtypes.Container{{
			Name:  "tinyvm",
			Image: &sandboxtypes.ImageSpec{Image: "sandswap://" + sandswapRef},
			Resources: &sandboxtypes.Resource{
				Cpu: cpu,
				Mem: fmt.Sprintf("%dMi", memMB),
			},
		}},
	}
	payload, err := json.Marshal(createReq)
	if err != nil {
		return nil, err
	}
	model := &models.TemplateDefinition{
		TemplateID:   templateID,
		InstanceType: cubeboxv1.InstanceType_cubebox.String(),
		Version:      DefaultTemplateVersion,
		Status:       StatusReady,
		Kind:         TemplateKindTemplate,
		DisplayName:  strings.TrimSpace(spec.DisplayName),
		RequestJSON:  string(payload),
	}
	if err := store.db.WithContext(ctx).Table(constants.TemplateDefinitionTableName).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "template_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"instance_type", "version", "status", "kind", "display_name", "request_json", "last_error", "deleted_at"}),
	}).Create(model).Error; err != nil {
		if isDuplicateKeyError(err) {
			// Not the template_id: the display alias is taken by another template.
			return nil, fmt.Errorf("%w: display name %q is already in use", ErrDuplicateTemplate, model.DisplayName)
		}
		return nil, err
	}
	invalidateTemplateCaches(templateID)
	info := templateInfoFromDefinition(*model)
	return &info, nil
}

// runtimeHandlerFromCreateRequestJSON reads the runtime handler out of a stored
// template request without validating the rest of the payload; templates that
// cannot be parsed report no handler.
func runtimeHandlerFromCreateRequestJSON(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	var req sandboxtypes.CreateCubeSandboxReq
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		return ""
	}
	return strings.TrimSpace(req.RuntimeHandler)
}
