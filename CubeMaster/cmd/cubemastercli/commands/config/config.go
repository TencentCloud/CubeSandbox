// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package config

import "github.com/urfave/cli"

var Command = cli.Command{
	Name:   "config",
	Hidden: true,
	Usage:  "CubeMaster configuration helpers",
	Subcommands: cli.Commands{
		stageCommand,
	},
}
