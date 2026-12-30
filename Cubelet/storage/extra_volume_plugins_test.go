// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	containerdconfig "github.com/containerd/containerd/v2/cmd/containerd/server/config"
	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	volpkg "github.com/tencentcloud/CubeSandbox/Cubelet/plugins/volume"
	volbinary "github.com/tencentcloud/CubeSandbox/Cubelet/plugins/volume/binary"
	volrpc "github.com/tencentcloud/CubeSandbox/Cubelet/plugins/volume/rpc"
	srvconfig "github.com/tencentcloud/CubeSandbox/Cubelet/services/server/config"
)

func loadShippedStorageConfig(t *testing.T) *Config {
	t.Helper()
	configPath := filepath.Join("..", "config", "config.toml")
	cfg := &srvconfig.Config{Config: &containerdconfig.Config{Version: 3}}
	require.NoError(t, srvconfig.LoadConfig(context.Background(), configPath, cfg))

	storageCfg := &Config{}
	storageURI := string(constants.InternalPlugin) + "." + constants.StorageID.ID()
	decoded, err := cfg.Decode(context.Background(), storageURI, storageCfg)
	require.NoError(t, err)
	out, ok := decoded.(*Config)
	require.True(t, ok)
	return out
}

func TestLoadExtraVolumePlugins_EmptyAndComments(t *testing.T) {
	plugins, err := loadExtraVolumePlugins("")
	require.NoError(t, err)
	require.Empty(t, plugins)

	plugins, err = loadExtraVolumePlugins("   ")
	require.NoError(t, err)
	require.Empty(t, plugins)

	emptyFile := filepath.Join(t.TempDir(), "empty.yaml")
	require.NoError(t, os.WriteFile(emptyFile, []byte("# no extra plugins\n"), 0600))
	plugins, err = loadExtraVolumePlugins(emptyFile)
	require.NoError(t, err)
	require.Empty(t, plugins)
}

func TestMergeExtraVolumePlugins_WithShippedConfig(t *testing.T) {
	baseCfg := loadShippedStorageConfig(t)
	origLen := len(baseCfg.VolumePlugins)
	require.GreaterOrEqual(t, origLen, 3)

	extraPath := filepath.Join(t.TempDir(), "extra-volume-plugins.yaml")
	yamlContent := `---
volume_plugins:
  - name: my-fs
    type: binary
    binary_path: /data/cube-shared/plugins/my-fs-node
  - name: archive_rpc
    type: rpc
    socket_path: /data/cube-shared/run/archive/node.sock
...
`
	require.NoError(t, os.WriteFile(extraPath, []byte(yamlContent), 0600))

	extra, err := loadExtraVolumePlugins(extraPath)
	require.NoError(t, err)
	require.Len(t, extra, 2)

	merged, err := mergeVolumePluginConfigs(baseCfg.VolumePlugins, extra)
	require.NoError(t, err)
	require.Len(t, baseCfg.VolumePlugins, origLen, "base config slice must not be mutated")
	require.Len(t, merged, origLen+2)

	require.Equal(t, "s3", merged[0].Name)
	require.Equal(t, "my-fs", merged[origLen].Name)
	require.Equal(t, volpkg.PluginTypeBinary, merged[origLen].Type)
	require.Equal(t, "/data/cube-shared/plugins/my-fs-node", merged[origLen].BinaryPath)

	require.Equal(t, "archive_rpc", merged[origLen+1].Name)
	require.Equal(t, volpkg.PluginTypeRPC, merged[origLen+1].Type)
	require.Equal(t, "/data/cube-shared/run/archive/node.sock", merged[origLen+1].SocketPath)

	for _, pc := range extra {
		var p volpkg.VolumePlugin
		if pc.Type == volpkg.PluginTypeBinary {
			p = volbinary.New(pc.Name)
		} else {
			p = volrpc.New(pc.Name)
		}
		require.NoError(t, p.Init(context.Background(), pc))
		require.NoError(t, p.Close())
	}
}

func TestLoadExtraVolumePlugins_PreservesLiteralPathCharacters(t *testing.T) {
	extraPath := filepath.Join(t.TempDir(), "literal-path.yaml")
	yamlContent := `volume_plugins:
  - name: quoted-fs
    type: binary
    binary_path: "/data/cube-shared/plugins/my fs/driver-$literal"
`
	require.NoError(t, os.WriteFile(extraPath, []byte(yamlContent), 0600))

	extra, err := loadExtraVolumePlugins(extraPath)
	require.NoError(t, err)
	require.Len(t, extra, 1)
	require.Equal(t, "/data/cube-shared/plugins/my fs/driver-$literal", extra[0].BinaryPath)
}

func TestMergeExtraVolumePlugins_DynamicDuplicateDetection(t *testing.T) {
	baseCfg := loadShippedStorageConfig(t)

	for _, builtin := range []string{"s3", "cos", "juicefs"} {
		t.Run("collides_with_"+builtin, func(t *testing.T) {
			extra := []volpkg.PluginConfig{{
				Name:       builtin,
				Type:       volpkg.PluginTypeRPC,
				SocketPath: "/data/cube-shared/run/dup.sock",
			}}
			_, err := mergeVolumePluginConfigs(baseCfg.VolumePlugins, extra)
			require.Error(t, err)
			require.Contains(t, err.Error(), "duplicate driver name")
		})
	}

	t.Run("duplicate_within_extra", func(t *testing.T) {
		extra := []volpkg.PluginConfig{
			{Name: "myfs", Type: volpkg.PluginTypeRPC, SocketPath: "/data/cube-shared/run/a.sock"},
			{Name: "myfs", Type: volpkg.PluginTypeBinary, BinaryPath: "/data/cube-shared/bin/b"},
		}
		_, err := mergeVolumePluginConfigs(baseCfg.VolumePlugins, extra)
		require.Error(t, err)
		require.Contains(t, err.Error(), "duplicate driver name")
	})
}

func TestLoadExtraVolumePlugins_InvalidInputs(t *testing.T) {
	t.Run("missing_file", func(t *testing.T) {
		_, err := loadExtraVolumePlugins(filepath.Join(t.TempDir(), "does-not-exist.yaml"))
		require.Error(t, err)
	})

	cases := []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name:    "invalid_yaml",
			content: "volume_plugins: [\n",
			wantErr: "decode",
		},
		{
			name: "unknown_top_level_field",
			content: `unknown_key: []
volume_plugins: []
`,
			wantErr: "not found",
		},
		{
			name: "unknown_entry_field",
			content: `volume_plugins:
  - name: myfs
    type: rpc
    socketPath: /data/cube-shared/run/a.sock
`,
			wantErr: "not found",
		},
		{
			name: "unsupported_extra_field",
			content: `volume_plugins:
  - name: myfs
    type: binary
    binary_path: /data/cube-shared/plugins/myfs-node
    extra:
      timeout: "30s"
`,
			wantErr: "not found",
		},
		{
			name: "multi_document_yaml",
			content: `volume_plugins: []
---
volume_plugins: []
`,
			wantErr: "multiple YAML documents",
		},
		{
			name: "invalid_name",
			content: `volume_plugins:
  - name: bad.name
    type: rpc
    socket_path: /data/cube-shared/run/a.sock
`,
			wantErr: "invalid name",
		},
		{
			name: "builtin_not_allowed",
			content: `volume_plugins:
  - name: mybuiltin
    type: builtin
`,
			wantErr: "not allowed",
		},
		{
			name: "unknown_type",
			content: `volume_plugins:
  - name: myfs
    type: sidecar
    socket_path: /data/cube-shared/run/a.sock
`,
			wantErr: "unknown type",
		},
		{
			name: "both_binary_and_socket",
			content: `volume_plugins:
  - name: myfs
    type: rpc
    socket_path: /data/cube-shared/run/a.sock
    binary_path: /data/cube-shared/bin/a
`,
			wantErr: "mutually exclusive",
		},
		{
			name: "missing_binary_path",
			content: `volume_plugins:
  - name: myfs
    type: binary
`,
			wantErr: "binary_path",
		},
		{
			name: "missing_socket_path",
			content: `volume_plugins:
  - name: myfs
    type: rpc
`,
			wantErr: "socket_path",
		},
		{
			name: "surrounding_whitespace",
			content: `volume_plugins:
  - name: myfs
    type: binary
    binary_path: " /data/cube-shared/bin/a"
`,
			wantErr: "surrounding whitespace",
		},
		{
			name: "control_char_in_path",
			content: `volume_plugins:
  - name: myfs
    type: rpc
    socket_path: "/data/cube-shared/a\nb"
`,
			wantErr: "control characters",
		},
		{
			name: "bare_unix_scheme",
			content: `volume_plugins:
  - name: myfs
    type: rpc
    socket_path: "unix://"
`,
			wantErr: "invalid socket_path",
		},
		{
			name: "bare_tcp_scheme",
			content: `volume_plugins:
  - name: myfs
    type: rpc
    socket_path: "tcp://"
`,
			wantErr: "invalid socket_path",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), tc.name+".yaml")
			require.NoError(t, os.WriteFile(p, []byte(tc.content), 0600))
			_, err := loadExtraVolumePlugins(p)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestInitVolumePlugins_RejectsInvalidExtraFileAtomically(t *testing.T) {
	baseCfg := loadShippedStorageConfig(t)
	badFile := filepath.Join(t.TempDir(), "bad.yaml")
	require.NoError(t, os.WriteFile(badFile, []byte(`volume_plugins:
  - name: first-valid
    type: rpc
    socket_path: /data/cube-shared/run/first.sock
  - name: s3
    type: rpc
    socket_path: /data/cube-shared/run/dup.sock
`), 0600))

	t.Setenv(extraVolumePluginsFileEnv, badFile)
	err := initVolumePlugins(context.Background(), baseCfg)
	require.Error(t, err)
	require.Contains(t, err.Error(), "duplicate driver name")
	require.False(t, volpkg.Global().Has("first-valid"), "failed init must not partially register earlier extra plugins")
}
