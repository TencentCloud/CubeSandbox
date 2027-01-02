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
	Usage:  "carry extra_conf.enable_host_mount from an installed config into the staged config in place (materializing missing keys from pre-switch releases as true, while null or post-switch omitted keys stay false)",
	Flags: []cli.Flag{
		&cli.StringFlag{
			Name:     "staged",
			Required: true,
			Usage:    "path to the staged config file to update in place",
		},
		&cli.StringFlag{
			Name:  "installed",
			Usage: "path to the installed config file whose effective host-mount switch is preserved on upgrade",
		},
		&cli.StringFlag{
			Name:  "baseline",
			Usage: "optional path to the previous release's baseline config used to distinguish pre-switch legacy configs from post-switch omitted keys",
		},
	},
	Action: func(c *cli.Context) error {
		staged := c.String("staged")
		if staged == "" {
			return errors.New("--staged is required")
		}
		return pkgconfig.StageHostMountFile(staged, c.String("installed"), c.String("baseline"))
	},
}
