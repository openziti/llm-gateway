// llm-gateway-desktop puts a lab's models on localhost, through its hub.
package main

import (
	"context"
	"os/signal"
	"syscall"

	"github.com/michaelquigley/df/dl"
	"github.com/michaelquigley/pfxlog"
	"github.com/openziti/llm-gateway/desktop/client"
	"github.com/openziti/llm-gateway/desktop/shell"
	"github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
)

func main() {
	dl.Init(dl.DefaultOptions().SetTrimPrefix("github.com/openziti/"))
	pfxlog.GlobalInit(logrus.WarnLevel, pfxlog.DefaultOptions().SetTrimPrefix("github.com/openziti/"))
	root := &cobra.Command{
		Use:   "llm-gateway-desktop",
		Short: "reach an llm-gateway hub's models on localhost",
	}
	root.AddCommand(newServeCommand().cmd, newDaemonCommand(), newWindowCommand(), newDesktopCommand())
	if err := root.Execute(); err != nil {
		dl.Fatal(err)
	}
}

type serveCommand struct {
	cmd *cobra.Command
}

func newServeCommand() *serveCommand {
	sc := &serveCommand{}
	sc.cmd = &cobra.Command{
		Use:          "serve",
		Short:        "run in the foreground, with no tray",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE:         sc.serve,
	}
	return sc
}

func (sc *serveCommand) serve(cmd *cobra.Command, _ []string) error {
	c, err := client.New(shell.DesktopIntegration())
	if err != nil {
		return err
	}
	return runUntilSignal(cmd, c.Run)
}

func runUntilSignal(cmd *cobra.Command, run func(context.Context) error) error {
	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	// a second signal ends the process without waiting on zrok.
	context.AfterFunc(ctx, stop)
	return run(ctx)
}

func newDaemonCommand() *cobra.Command {
	return &cobra.Command{
		Use:          "daemon",
		Short:        "run the tray, local door, and window's server",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runUntilSignal(cmd, shell.Daemon)
		},
	}
}

func newWindowCommand() *cobra.Command {
	return &cobra.Command{
		Use:          "window",
		Short:        "open the running daemon's window",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return shell.Window(cmd.OutOrStdout())
		},
	}
}

func newDesktopCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "desktop", Short: "manage the Linux desktop launcher"}
	cmd.AddCommand(&cobra.Command{
		Use:          "integrate",
		Short:        "add the desktop launcher and icons",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(_ *cobra.Command, _ []string) error {
			return shell.Integrate(true)
		},
	}, &cobra.Command{
		Use:          "remove",
		Short:        "remove the desktop launcher and icons",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(_ *cobra.Command, _ []string) error {
			return shell.Integrate(false)
		},
	})
	return cmd
}
