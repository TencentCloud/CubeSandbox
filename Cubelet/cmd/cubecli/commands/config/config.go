// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package config

import "github.com/urfave/cli/v2"

var Command = &cli.Command{
	Name:   "config",
	Hidden: true,
	Usage:  "Cubelet configuration helpers",
	Subcommands: []*cli.Command{
		stageConfig,
	},
}
