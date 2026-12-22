// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"github.com/urfave/cli/v2"

	pkgconfig "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
)

var stageConfig = &cli.Command{
	Name:   "stage",
	Hidden: true,
	Usage:  "merge node-local settings from an installed config and validate the staged config in place",
	Flags: []cli.Flag{
		&cli.StringFlag{
			Name:     "staged",
			Required: true,
			Usage:    "path to the staged config file to merge and validate in place",
		},
		&cli.StringFlag{
			Name:  "installed",
			Usage: "path to the installed config file whose node-local settings are preserved on upgrade",
		},
	},
	Action: func(c *cli.Context) error {
		return pkgconfig.StageFile(c.String("staged"), c.String("installed"))
	},
}
