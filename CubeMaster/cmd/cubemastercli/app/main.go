// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package app provides the main entry point for the CubeMaster CLI.
package app

import (
	"fmt"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/cmd/cubemastercli/commands"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/cmd/cubemastercli/commands/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/cmd/cubemastercli/commands/cubebox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/cmd/cubemastercli/commands/version"
	pkgv "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/version"
	"github.com/urfave/cli"
)

var extraCmds = []cli.Command{}

func init() {
	cli.VersionPrinter = func(c *cli.Context) {
		fmt.Println(pkgv.VersionString("cubemastercli"))
	}
}

const usage = `cubemastercli --help`

func New() *cli.App {
	app := cli.NewApp()
	app.Name = "cubemastercli"
	app.Version = pkgv.ShowVersion()
	app.Usage = usage
	app.Description = `cubemastercli cli tools`
	app.Flags = commands.PublicConnectionFlags()
	app.Commands = append([]cli.Command{
		version.Command,
		config.Command,
		cubebox.Command,
		cubebox.MultiRun,
		cubebox.ListCommand,
		cubebox.InfoCommand,
		cubebox.SandboxCommand,
		cubebox.SnapshotCommand,
		cubebox.StorageCommand,
		cubebox.OperationCommand,
		cubebox.TemplateCommand,
		cubebox.VolumeCommand,
		cubebox.ListInventoryCommand,
	}, extraCmds...)
	app.Before = func(context *cli.Context) error {
		return nil
	}
	return app
}
