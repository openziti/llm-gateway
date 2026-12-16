package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/michaelquigley/df/dd"
	"github.com/openziti/llm-gateway/gateway"
	"github.com/openziti/llm-gateway/providers"
	"github.com/openziti/llm-gateway/status"
	"github.com/spf13/cobra"
)

const (
	statusKeyEnv     = "LLM_GATEWAY_KEY"
	statusTimeout    = 30 * time.Second
	statusSummary    = 15 * time.Minute
	statusMaxBody    = 32 << 20
	statusSnapshotAt = "/gateway/v1/snapshot"
	statusWindowAt   = "/gateway/v1/window"
	statusRequestsAt = "/gateway/v1/requests"
)

// statusCommand is the status surface's first reader. it renders what the hub
// returns and computes nothing the hub did not send but means over sums.
type statusCommand struct {
	cmd      *cobra.Command
	url      string
	caCert   string
	key      string
	requests int
	json     bool
}

func newStatusCommand() *statusCommand {
	sc := &statusCommand{}
	sc.cmd = &cobra.Command{
		Use:          "status",
		Short:        "show what a running gateway knows about its endpoints, models, and traffic",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE:         sc.status,
	}
	sc.cmd.Flags().StringVar(&sc.url, "url", "http://localhost:8080", "gateway URL")
	sc.cmd.Flags().StringVar(&sc.caCert, "ca-cert", "", "PEM file of the certificate authority to trust for an https gateway")
	sc.cmd.Flags().StringVar(&sc.key, "key", "", "API key (default $"+statusKeyEnv+")")
	sc.cmd.Flags().IntVar(&sc.requests, "requests", 0, "also show the last n requests (needs a root key)")
	sc.cmd.Flags().BoolVar(&sc.json, "json", false, "print the hub's responses as it sent them")
	return sc
}

func (sc *statusCommand) status(cmd *cobra.Command, _ []string) error {
	if sc.requests < 0 {
		return fmt.Errorf("--requests must not be negative")
	}
	key := sc.key
	if key == "" {
		key = os.Getenv(statusKeyEnv)
	}
	client, err := gateway.NewTrustingClient(sc.caCert)
	if err != nil {
		return fmt.Errorf("--ca-cert: %w", err)
	}
	hub := &hubReader{
		base:   strings.TrimRight(sc.url, "/"),
		key:    key,
		client: &http.Client{Transport: client.Transport, Timeout: statusTimeout},
	}

	snapshotRaw, err := hub.get(statusSnapshotAt)
	if err != nil {
		return err
	}
	windowRaw, err := hub.get(statusWindowAt)
	if err != nil {
		return err
	}
	var requestsRaw []byte
	if sc.requests > 0 {
		if requestsRaw, err = hub.get(fmt.Sprintf("%s?limit=%d", statusRequestsAt, sc.requests)); err != nil {
			return err
		}
	}

	out := cmd.OutOrStdout()
	if sc.json {
		// one document, each part verbatim as the hub sent it.
		fmt.Fprintf(out, `{"snapshot":%s,"window":%s`, bytes.TrimSpace(snapshotRaw), bytes.TrimSpace(windowRaw))
		if requestsRaw != nil {
			fmt.Fprintf(out, `,"requests":%s`, bytes.TrimSpace(requestsRaw))
		}
		fmt.Fprintln(out, "}")
		return nil
	}

	// the forgiving bind ignores fields a newer hub adds.
	snapshot, err := dd.NewJSON[status.Snapshot](snapshotRaw)
	if err != nil {
		return fmt.Errorf("decode snapshot: %w", err)
	}
	window, err := dd.NewJSON[status.Window](windowRaw)
	if err != nil {
		return fmt.Errorf("decode window: %w", err)
	}
	var page *status.RequestPage
	if requestsRaw != nil {
		if page, err = dd.NewJSON[status.RequestPage](requestsRaw); err != nil {
			return fmt.Errorf("decode requests: %w", err)
		}
	}
	renderStatus(out, snapshot, window, page)
	return nil
}

type hubReader struct {
	base   string
	key    string
	client *http.Client
}

func (h *hubReader) get(path string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, h.base+path, nil)
	if err != nil {
		return nil, err
	}
	if h.key != "" {
		req.Header.Set("Authorization", "Bearer "+h.key)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, statusMaxBody))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if resp.StatusCode == http.StatusOK {
		return body, nil
	}

	message := strings.TrimSpace(string(body))
	// every route under /gateway/v1 answers errors in the gateway's one
	// envelope.
	if envelope, derr := dd.NewJSON[providers.ErrorResponse](body); derr == nil && envelope.Error.Message != "" {
		message = envelope.Error.Message
	}
	if resp.StatusCode == http.StatusForbidden {
		// the hub names the level the route needs.
		return nil, fmt.Errorf("%s", message)
	}
	return nil, fmt.Errorf("%s answered HTTP %d: %s", path, resp.StatusCode, message)
}

func renderStatus(out io.Writer, snap *status.Snapshot, win *status.Window, page *status.RequestPage) {
	// the hub's clock, so a reader need not trust its own.
	uptime := seconds(snap.UptimeS)
	hubNow := snap.StartedAt.Add(uptime)

	fmt.Fprintf(out, "llm-gateway %s, up %s, %d in flight\n", snap.Version, uptime.Round(time.Second), snap.InFlight)

	fmt.Fprintln(out, "\nendpoints")
	tw := table(out)
	for _, ep := range snap.Endpoints {
		probe := "never probed"
		if ep.ProbedAt != nil {
			probe = fmt.Sprintf("probed %s ago", hubNow.Sub(*ep.ProbedAt).Round(time.Second))
			if ep.ProbeS != nil {
				probe += fmt.Sprintf(" in %s", formatSeconds(*ep.ProbeS))
			}
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\n", ep.Name, ep.State, probe, ep.ModelsSource, listOrNone(ep.Models))
	}
	tw.Flush()
	if len(snap.Endpoints) == 0 {
		fmt.Fprintln(out, "  none")
	}
	for _, ep := range snap.Endpoints {
		if ep.Mismatch == nil {
			continue
		}
		var parts []string
		if len(ep.Mismatch.Missing) > 0 {
			parts = append(parts, "declared but not listed: "+strings.Join(ep.Mismatch.Missing, ", "))
		}
		if len(ep.Mismatch.Extra) > 0 {
			parts = append(parts, "listed but not declared: "+strings.Join(ep.Mismatch.Extra, ", "))
		}
		fmt.Fprintf(out, "  %s mismatch, %s\n", ep.Name, strings.Join(parts, "; "))
	}

	if len(snap.Hosts) > 0 {
		renderHosts(out, snap.Hosts, hubNow)
	}

	fmt.Fprintln(out, "\nmodels")
	tw = table(out)
	for _, m := range snap.Models {
		servable := "not servable"
		if m.Servable {
			servable = "servable"
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\n", m.ID, servable, strings.Join(m.Pool, ", "))
	}
	tw.Flush()
	if len(snap.Models) == 0 {
		fmt.Fprintln(out, "  none")
	}

	fmt.Fprintf(out, "\nlast %d minutes\n", int(statusSummary.Minutes()))
	cutoff := hubNow.Add(-statusSummary)
	tw = table(out)
	rows := 0
	for _, series := range win.Models {
		var sum status.Bucket
		for _, b := range series.Buckets {
			if b.Start.Before(cutoff) {
				continue
			}
			sum.Requests += b.Requests
			sum.Errors += b.Errors
			sum.DurationSumS += b.DurationSumS
			sum.TTFTCount += b.TTFTCount
			sum.TTFTSumS += b.TTFTSumS
			sum.TPSCount += b.TPSCount
			sum.TPSSum += b.TPSSum
		}
		if sum.Requests == 0 {
			continue
		}
		if rows == 0 {
			fmt.Fprintln(tw, "  model\trequests\terrors\tmean duration\tmean ttft\tmean tok/s")
		}
		rows++
		fmt.Fprintf(tw, "  %s\t%d\t%d\t%s\t%s\t%s\n", series.Name, sum.Requests, sum.Errors,
			formatSeconds(sum.DurationSumS/float64(sum.Requests)),
			meanOr(sum.TTFTSumS, sum.TTFTCount, formatSeconds),
			meanOr(sum.TPSSum, sum.TPSCount, func(v float64) string { return fmt.Sprintf("%.1f", v) }))
	}
	tw.Flush()
	if rows == 0 {
		fmt.Fprintln(out, "  no requests")
	}

	fmt.Fprintln(out, "\nrecent refusals")
	tw = table(out)
	for _, r := range win.Recent {
		fmt.Fprintf(tw, "  %s\t%s\t%s\n", r.At.Local().Format(time.TimeOnly), r.Reason, r.Model)
	}
	tw.Flush()
	if len(win.Recent) == 0 {
		fmt.Fprintln(out, "  none")
	}

	if page != nil {
		fmt.Fprintln(out, "\nrecent requests")
		if page.Gap {
			fmt.Fprintln(out, "  (older requests are no longer held)")
		}
		tw = table(out)
		for _, r := range page.Requests {
			served := r.Endpoint
			if served == "" {
				served = r.Provider
			}
			tokens := "-"
			if r.TotalTokens != nil {
				tokens = fmt.Sprintf("%d tokens", *r.TotalTokens)
			}
			ttft, tps := "-", "-"
			if r.TTFTS != nil {
				ttft = "ttft " + formatSeconds(*r.TTFTS)
			}
			if r.TokensPerS != nil {
				tps = fmt.Sprintf("%.1f tok/s", *r.TokensPerS)
			}
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.At.Local().Format(time.TimeOnly), r.Key, r.Model,
				served, formatSeconds(r.DurationS), ttft, tps, tokens, r.ErrorType)
		}
		tw.Flush()
		if len(page.Requests) == 0 {
			fmt.Fprintln(out, "  none")
		}
	}
}

// renderHosts prints each inference host. who claimed a GPU, and the note, are
// there only when the key read them.
func renderHosts(out io.Writer, hosts []status.Host, hubNow time.Time) {
	ago := func(at time.Time) time.Duration { return max(0, hubNow.Sub(at)).Round(time.Second) }
	fmt.Fprintln(out, "\nhosts")
	for _, host := range hosts {
		reach := "reachable"
		if !host.Reachable {
			reach = "unreachable, never answered"
			if host.PolledAt != nil {
				reach = fmt.Sprintf("unreachable, last answered %s ago", ago(*host.PolledAt))
			}
		}
		fmt.Fprintf(out, "  %s  %s\n", host.Name, reach)
		tw := table(out)
		for _, gpu := range host.GPUs {
			memory, use, other := "-", "-", "-"
			if gpu.MemoryUsedMiB != nil && gpu.MemoryTotalMiB != nil {
				memory = fmt.Sprintf("%d/%d MiB", *gpu.MemoryUsedMiB, *gpu.MemoryTotalMiB)
			}
			if gpu.UtilizationPct != nil {
				use = fmt.Sprintf("%g%% busy", *gpu.UtilizationPct)
			}
			if gpu.OtherMiB != nil {
				other = fmt.Sprintf("%d MiB held by something else", *gpu.OtherMiB)
			}
			fmt.Fprintf(tw, "    gpu %d\t%s\t%s\t%s\t%s\n", gpu.Index, gpu.Name, memory, use, other)
		}
		tw.Flush()
		tw = table(out)
		for _, engine := range host.Engines {
			fmt.Fprintf(tw, "    engine %s\t%s", engine.Name, engine.State)
			if engine.Since != nil {
				// since is the runner's, so a live engine's is when it started and not
				// when it began loading, draining, or failing to answer.
				word := "up"
				if engine.State == "stopped" || engine.State == "claimed" || engine.State == "failed" {
					word = "for"
				}
				fmt.Fprintf(tw, "\t%s %s", word, ago(*engine.Since))
			}
			fmt.Fprintln(tw)
		}
		tw.Flush()
		for _, claim := range host.Claims {
			fmt.Fprintf(out, "    claim on gpu %d  %s  made %s ago", claim.GPU, claim.State, ago(claim.Since))
			if claim.By != nil {
				fmt.Fprintf(out, "  by %q", *claim.By)
			}
			if claim.Note != nil && *claim.Note != "" {
				fmt.Fprintf(out, "  note %q", *claim.Note)
			}
			fmt.Fprintln(out)
			if len(claim.Conflicts) > 0 {
				fmt.Fprintf(out, "      still running %s\n", strings.Join(claim.Conflicts, ", "))
			}
		}
	}
}

func table(out io.Writer) *tabwriter.Writer {
	return tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
}

func seconds(s float64) time.Duration {
	return time.Duration(s * float64(time.Second))
}

func formatSeconds(s float64) string {
	return fmt.Sprintf("%.2fs", s)
}

// meanOr formats sum over count, or "-" when nothing was measured.
func meanOr(sum float64, count int, format func(float64) string) string {
	if count == 0 {
		return "-"
	}
	return format(sum / float64(count))
}

func listOrNone(items []string) string {
	if len(items) == 0 {
		return "(none)"
	}
	return strings.Join(items, ", ")
}
