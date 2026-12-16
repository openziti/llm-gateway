package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"os/signal"
	"os/user"
	"slices"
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
	cmd := &cobra.Command{Use: "harness", Short: "run, inspect, or claim a GPU from a local inference harness"}
	var note string
	var now bool
	claim := &cobra.Command{Use: "claim <gpu>", Short: "keep inference off a GPU until it is released", Args: cobra.ExactArgs(1), SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			request := &harness.ClaimRequest{Note: note, Grace: harness.GraceHost}
			if now {
				request.Grace = harness.GraceNone
			}
			return harnessVerb(cmd, args[0], func(client *harness.Client, gpu int, by string) (*harness.State, error) {
				request.By = by
				state, err := client.Claim(cmd.Context(), gpu, request)
				if err != nil || !now {
					return state, err
				}
				return awaitHeld(cmd.Context(), state, gpu, client.State)
			})
		}}
	claim.Flags().StringVar(&note, "note", "", "what the GPU is wanted for")
	claim.Flags().BoolVar(&now, "now", false, "stop its engines at once, with no grace, and wait until they have stopped")
	release := &cobra.Command{Use: "release <gpu>", Short: "release a GPU and start what its claim stopped", Args: cobra.ExactArgs(1), SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return harnessVerb(cmd, args[0], func(client *harness.Client, gpu int, by string) (*harness.State, error) {
				return client.Release(cmd.Context(), gpu, &harness.EngineAction{By: by})
			})
		}}
	cmd.AddCommand(
		&cobra.Command{Use: "run <config>", Short: "run the harness", Args: cobra.ExactArgs(1), SilenceUsage: true, RunE: runHarness},
		&cobra.Command{Use: "status", Short: "show the local harness status", Args: cobra.NoArgs, SilenceUsage: true, RunE: harnessStatus},
		claim, release,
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
			if err := gateway.RequirePrivateShare(token); err != nil {
				return fmt.Errorf("zrok.share.token: %w", err)
			}
			share, err = gateway.NewShareFromToken(token)
		} else {
			share, err = gateway.NewShare(cfg.Zrok.Share.Mode, nil)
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

// awaitHeld polls the harness until a claim just made is held, and returns the
// last state it read. the error is nil only when the claim is held and no
// declared engine is still running on the GPU.
func awaitHeld(ctx context.Context, state *harness.State, gpu int, read func(context.Context) (*harness.State, error)) (*harness.State, error) {
	ctx, cancel := context.WithTimeout(ctx, harness.VerbTimeout)
	defer cancel()
	made := claimOn(state, gpu)
	for claim := made; ; claim = claimOn(state, gpu) {
		if claim == nil || !claim.Since.Equal(made.Since) {
			return state, fmt.Errorf("gpu %d was released before its claim was held", gpu)
		}
		if claim.State == harness.ClaimHeld {
			break
		}
		select {
		case <-ctx.Done():
			return state, notFree(state, gpu, "its claim is still pending")
		case <-time.After(time.Second):
		}
		next, err := read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return state, notFree(state, gpu, "its claim is still pending")
			}
			return state, fmt.Errorf("gpu %d is claimed, but whether it is held is unknown: %w", gpu, err)
		}
		state = next
	}
	if len(runningOn(state, gpu)) != 0 {
		return state, notFree(state, gpu, "its claim is held")
	}
	return state, nil
}

func claimOn(state *harness.State, gpu int) *harness.Claim {
	for i := range state.Claims {
		if state.Claims[i].GPU == gpu {
			return &state.Claims[i]
		}
	}
	return nil
}

func runningOn(state *harness.State, gpu int) []string {
	var names []string
	for _, engine := range state.Engines {
		if engine.State == harness.Running && slices.Contains(engine.GPUs, gpu) {
			names = append(names, engine.Name)
		}
	}
	return names
}

func notFree(state *harness.State, gpu int, claim string) error {
	running := "no engine"
	if names := runningOn(state, gpu); len(names) != 0 {
		running = strings.Join(names, ", ")
	}
	return fmt.Errorf("gpu %d is not free: %s, with %s still running", gpu, claim, running)
}

// harnessVerb sends a claim or release as this account, and prints the state
// it gets back, if any, ahead of its error.
func harnessVerb(cmd *cobra.Command, arg string, send func(*harness.Client, int, string) (*harness.State, error)) error {
	gpu, err := strconv.Atoi(arg)
	if err != nil || gpu < 0 {
		return fmt.Errorf("invalid gpu %q: expected an index", arg)
	}
	account, err := user.Current()
	if err != nil {
		return fmt.Errorf("find this account's name: %w", err)
	}
	client, err := harness.NewLocalClient()
	if err != nil {
		return err
	}
	state, err := send(client, gpu, account.Username)
	if state != nil {
		renderHarnessStatus(cmd.OutOrStdout(), state)
	}
	return err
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
	if len(state.Claims) == 0 {
		return
	}
	fmt.Fprintln(out, "claims")
	for _, claim := range state.Claims {
		fmt.Fprintf(out, "  gpu %d  %s  since %s", claim.GPU, claim.State, claim.Since.Format(time.RFC3339))
		if claim.GraceUntil != nil {
			fmt.Fprintf(out, "  grace until %s", claim.GraceUntil.Format(time.RFC3339))
		}
		fmt.Fprintf(out, "  by %q", claim.By)
		if claim.Note != "" {
			fmt.Fprintf(out, "  note %q", claim.Note)
		}
		fmt.Fprintln(out)
		if len(claim.Stopped) != 0 {
			fmt.Fprintf(out, "    restarts on release %s\n", strings.Join(claim.Stopped, ", "))
		}
		if len(claim.Conflicts) != 0 {
			fmt.Fprintf(out, "    still running %s\n", strings.Join(claim.Conflicts, ", "))
		}
	}
}
