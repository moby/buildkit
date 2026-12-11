package main

import (
	"fmt"
	"os"
	"text/tabwriter"

	bccommon "github.com/moby/buildkit/cmd/buildctl/common"
	"github.com/pkg/errors"
	"github.com/tonistiigi/units"
	"github.com/urfave/cli/v3"
)

var cacheMountCommand = &cli.Command{
	Name:  "cache-mount",
	Usage: "manage cache mounts kept on the daemon host",
	Commands: []*cli.Command{
		cacheMountListCommand,
		cacheMountCreateCommand,
		cacheMountRemoveCommand,
		cacheMountResetCommand,
	},
}

var cacheMountListCommand = &cli.Command{
	Name:    "ls",
	Aliases: []string{"list"},
	Usage:   "list host-backed cache mount IDs",
	Action:  commandAction(cacheMountList),
	Flags: []cli.Flag{
		&cli.BoolFlag{
			Name:  "size",
			Usage: "Show disk usage, which reads every file of every cache",
		},
		&cli.StringFlag{
			Name:  "format",
			Usage: "Format the output using the given Go template, e.g, '{{json .}}'",
		},
	},
}

var cacheMountCreateCommand = &cli.Command{
	Name:      "create",
	Usage:     "keep a cache mount ID on the daemon host",
	ArgsUsage: "ID",
	Action:    commandAction(cacheMountCreate),
}

var cacheMountRemoveCommand = &cli.Command{
	Name:      "rm",
	Aliases:   []string{"remove"},
	Usage:     "delete a host-backed cache mount ID and its contents",
	ArgsUsage: "ID",
	Action:    commandAction(cacheMountRemove),
}

var cacheMountResetCommand = &cli.Command{
	Name:      "reset",
	Usage:     "empty a host-backed cache mount ID",
	ArgsUsage: "ID",
	Action:    commandAction(cacheMountReset),
}

func cacheMountID(clicontext *cli.Command) (string, error) {
	if clicontext.Args().Len() != 1 {
		return "", errors.Errorf("%q requires exactly one cache mount ID", clicontext.FullName())
	}
	return clicontext.Args().First(), nil
}

func cacheMountList(clicontext *cli.Command) error {
	c, err := bccommon.ResolveClient(clicontext)
	if err != nil {
		return err
	}
	list, err := c.ListCacheMounts(bccommon.CommandContext(clicontext), clicontext.Bool("size"))
	if err != nil {
		return err
	}

	if format := clicontext.String("format"); format != "" {
		tmpl, err := bccommon.ParseTemplate(format)
		if err != nil {
			return err
		}
		if err := tmpl.Execute(clicontext.Root().Writer, list); err != nil {
			return err
		}
		_, err = fmt.Fprint(clicontext.Root().Writer, "\n")
		return err
	}

	tw := tabwriter.NewWriter(os.Stdout, 1, 8, 1, '\t', 0)
	fmt.Fprintln(tw, "ID\tINSTANCES\tSIZE")
	for _, m := range list {
		size := "-"
		if m.Size >= 0 {
			size = fmt.Sprintf("%.2f", units.Bytes(m.Size))
		}
		fmt.Fprintf(tw, "%s\t%d\t%s\n", m.ID, m.Instances, size)
	}
	return tw.Flush()
}

func cacheMountCreate(clicontext *cli.Command) error {
	id, err := cacheMountID(clicontext)
	if err != nil {
		return err
	}
	c, err := bccommon.ResolveClient(clicontext)
	if err != nil {
		return err
	}
	return c.CreateCacheMount(bccommon.CommandContext(clicontext), id)
}

func cacheMountRemove(clicontext *cli.Command) error {
	id, err := cacheMountID(clicontext)
	if err != nil {
		return err
	}
	c, err := bccommon.ResolveClient(clicontext)
	if err != nil {
		return err
	}
	return c.RemoveCacheMount(bccommon.CommandContext(clicontext), id)
}

func cacheMountReset(clicontext *cli.Command) error {
	id, err := cacheMountID(clicontext)
	if err != nil {
		return err
	}
	c, err := bccommon.ResolveClient(clicontext)
	if err != nil {
		return err
	}
	return c.ResetCacheMount(bccommon.CommandContext(clicontext), id)
}
