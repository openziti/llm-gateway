package main

import (
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/michaelquigley/df/dl"
	"github.com/openziti/llm-gateway/gateway"
	"github.com/openziti/llm-gateway/harness"
	"github.com/spf13/cobra"
)

func newHarnessCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "harness", Short: "run or inspect a local inference harness"}
	cmd.AddCommand(
		&cobra.Command{Use: "run <config>", Short: "run the harness", Args: cobra.ExactArgs(1), RunE: runHarness},
		&cobra.Command{Use: "status", Short: "show the local harness status", Args: cobra.NoArgs, RunE: harnessStatus},
	)
	return cmd
}

func runHarness(cmd *cobra.Command, args []string) error {
	cfg, err := harness.LoadConfig(args[0])
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	server, err := harness.NewServer(ctx, cfg)
	if err != nil {
		return err
	}
	var listeners []net.Listener
	if cfg.Listen != "" {
		var tlsConfig *tls.Config
		if cfg.TLS != nil {
			tlsConfig, err = gateway.ServerTLSConfig(cfg.TLS.Cert, cfg.TLS.Key)
			if err != nil {
				return fmt.Errorf("load harness tls certificate and key: %w", err)
			}
		}
		listener, err := net.Listen("tcp", cfg.Listen)
		if err != nil {
			return fmt.Errorf("listen on %q: %w", cfg.Listen, err)
		}
		defer listener.Close()
		scheme := "http"
		if tlsConfig != nil {
			listener = tls.NewListener(listener, tlsConfig)
			scheme = "https"
		}
		dl.Infof("harness listening on %q (%s)", listener.Addr(), scheme)
		listeners = append(listeners, listener)
	}
	if cfg.ZrokEnabled() {
		var share *gateway.Share
		if token := cfg.Zrok.Share.Token; token != "" {
			share, err = gateway.NewShareFromToken(token)
		} else {
			share, err = gateway.NewShare(cfg.Zrok.Share.Mode)
		}
		if err != nil {
			return fmt.Errorf("serve harness via zrok: %w", err)
		}
		defer share.Close()
		if token, generated := share.GeneratedToken(); generated {
			dl.Infof("harness serving via zrok share %q", token)
		} else {
			dl.Info("harness serving via persistent zrok share")
		}
		listeners = append(listeners, share.Listener())
	}
	return server.Serve(ctx, listeners...)
}

func harnessStatus(cmd *cobra.Command, _ []string) error {
	client, err := harness.NewLocalClient()
	if err != nil {
		return err
	}
	state, err := client.State(cmd.Context())
	if err != nil {
		return err
	}
	renderHarnessStatus(cmd.OutOrStdout(), state)
	return nil
}

func renderHarnessStatus(out io.Writer, state *harness.State) {
	fmt.Fprintln(out, "gpus")
	for _, gpu := range state.GPUs {
		fmt.Fprintf(out, "  %d %s", gpu.Index, gpu.Name)
		if gpu.MemoryUsedMiB != nil && gpu.MemoryTotalMiB != nil {
			fmt.Fprintf(out, "  %d/%d MiB used", *gpu.MemoryUsedMiB, *gpu.MemoryTotalMiB)
		}
		if gpu.OtherMiB != nil {
			fmt.Fprintf(out, "  %d MiB other", *gpu.OtherMiB)
		}
		if gpu.UtilizationPct != nil {
			fmt.Fprintf(out, "  %g%% utilization", *gpu.UtilizationPct)
		}
		fmt.Fprintln(out)
	}
	fmt.Fprintln(out, "engines")
	for _, engine := range state.Engines {
		gpus := make([]string, 0, len(engine.GPUs))
		for _, index := range engine.GPUs {
			gpus = append(gpus, strconv.Itoa(index))
		}
		fmt.Fprintf(out, "  %s  %s  gpus [%s]", engine.Name, engine.State, strings.Join(gpus, ", "))
		if engine.Since != nil {
			fmt.Fprintf(out, "  since %s", engine.Since.Format(time.RFC3339))
		}
		fmt.Fprintln(out)
		if change := engine.LastChange; change != nil {
			fmt.Fprintf(out, "    last change %s at %s by %q why %q\n", change.Verb, change.When.Format(time.RFC3339), change.By, change.Why)
		}
	}
}
