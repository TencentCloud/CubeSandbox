// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package disk

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/pkg/oci"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
)

func GetNICQueues(cpu int64) int64 {
	if cpu > 36 {
		return 4
	} else if cpu > 12 {
		return 2
	} else {
		return 1
	}
}

func RemoveDiskQuota(ctx context.Context, client oci.Client, ctr *containers.Container, spec *oci.Spec) error {
	diskOpt, ok := spec.Annotations[constants.AnnotationsMountListKey]
	if !ok {
		return nil
	}

	var diskConfig []CubeDiskConfig
	if err := json.Unmarshal([]byte(diskOpt), &diskConfig); err != nil {
		return fmt.Errorf("failed to unmarshal disk config: %v", err)
	}

	for i := range diskConfig {
		diskConfig[i].FSQuota = 0
	}

	diskAnno, err := json.Marshal(diskConfig)
	if err != nil {
		return fmt.Errorf("failed to marshal disk config: %v", err)
	}

	spec.Annotations[constants.AnnotationsMountListKey] = string(diskAnno)

	return nil
}
