// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"

	pkgconfig "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/urfave/cli"
)

var stageCommand = cli.Command{
	Name:   "stage",
	Hidden: true,
	Usage:  "carry extra_conf.enable_host_mount from an installed config into the staged config in place",
	Flags: []cli.Flag{
		&cli.StringFlag{
			Name:     "staged",
			Required: true,
			Usage:    "path to the staged config file to update in place",
		},
		&cli.StringFlag{
			Name:  "installed",
			Usage: "path to the installed config file whose host-mount switch is preserved on upgrade",
		},
	},
	Action: func(c *cli.Context) error {
		staged := c.String("staged")
		if staged == "" {
			return errors.New("--staged is required")
		}
		return pkgconfig.StageHostMountFile(staged, c.String("installed"))
	},
}
