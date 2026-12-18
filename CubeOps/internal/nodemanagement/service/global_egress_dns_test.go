// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/config"
)

func TestGlobalEgressInitialAllowFollowDNS(t *testing.T) {
	path := filepath.Join(t.TempDir(), "resolv.conf")
	cfg := config.GlobalEgressConfig{
		InitialAllowOut:       "10.0.0.1/32:53:UDP,10.1.0.0/16",
		InitialAllowFollowDNS: true,
	}
	explicit := []string{"10.0.0.1:53:udp", "10.1.0.0/16"}

	// Neither an unreadable file nor a resolver without IPv4 blocks startup.
	for _, content := range []string{"", "nameserver ::1\nnameserver bogus\n# nameserver 10.0.0.3\n"} {
		if content != "" {
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		}
		spec, err := initialGlobalEgressSpec(t.Context(), cfg, path)
		require.NoError(t, err)
		require.Equal(t, explicit, spec.AllowOut)
	}

	require.NoError(t, os.WriteFile(path, []byte(`nameserver 10.0.0.1
nameserver 127.0.0.53
nameserver 169.254.20.10
nameserver ::1
  nameserver 10.0.0.2 # secondary
nameserver 10.0.0.2
search example.com
`), 0o600))
	spec, err := initialGlobalEgressSpec(t.Context(), cfg, path)
	require.NoError(t, err)
	require.Equal(t, []string{
		"10.0.0.1:53:tcp", "10.0.0.1:53:udp",
		"10.0.0.2:53:tcp", "10.0.0.2:53:udp", "10.1.0.0/16",
	}, spec.AllowOut)

	cfg.InitialAllowFollowDNS = false
	spec, err = initialGlobalEgressSpec(t.Context(), cfg, path)
	require.NoError(t, err)
	require.Equal(t, explicit, spec.AllowOut)
}
