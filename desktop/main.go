// llm-gateway-desktop puts a lab's models on localhost, through its hub.
package main

import (
	"context"
	"os/signal"
	"syscall"

	"github.com/michaelquigley/df/dl"
	"github.com/michaelquigley/pfxlog"
	"github.com/openziti/llm-gateway/desktop/client"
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
	root.AddCommand(newServeCommand().cmd)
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
	c, err := client.New()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	// a second signal ends the process without waiting on zrok.
	context.AfterFunc(ctx, stop)
	return c.Run(ctx)
}
