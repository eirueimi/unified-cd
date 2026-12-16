package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/spf13/cobra"
)

// (isCancellationErr is defined in wait.go, shared by both the `logs -f` and
// `run --wait --follow` follow loops.)

// newLogsCmd creates a command that displays logs for a run.
func newLogsCmd(resolve func() (Config, error)) *cobra.Command {
	var follow, timestamps, showStep bool
	var onlySteps []string
	var tail int
	var grep, download string
	cmd := &cobra.Command{
		Use:   "logs <run-id>",
		Short: "print logs for a run (with -f to follow)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true // runtime errors are not usage errors
			cfg, err := resolve()
			if err != nil {
				return err
			}
			runID := args[0]
			var after int64
			ctx := cmd.Context()

			fl := cmd.Flags()
			tailSet, grepSet, downloadSet := fl.Changed("tail"), fl.Changed("grep"), fl.Changed("download")
			var viewFlags []string
			for _, n := range []string{"timestamps", "step", "only-step"} {
				if fl.Changed(n) {
					viewFlags = append(viewFlags, n)
				}
			}
			if err := validateLogsFlags(follow, tail, tailSet, grep, grepSet, download, downloadSet, viewFlags); err != nil {
				return err
			}
			if downloadSet {
				return downloadLogArchive(ctx, cfg, runID, download, cmd.OutOrStdout(), cmd.ErrOrStderr())
			}

			// When prefixing lines with their step, fetch the step list once to
			// resolve indices to names (best-effort — nil map falls back to
			// "step N" / "System").
			var stepNames map[int]string
			if showStep {
				stepNames = fetchStepNames(ctx, cfg, http.DefaultClient, runID)
			}

			// --only-step filtering is client-side so it works against
			// controllers whose log endpoint has no step filter. Unlike
			// --step labelling, a failed steps fetch is an error here:
			// silently printing nothing would be wrong.
			var filter *stepFilter
			if len(onlySteps) > 0 {
				filter = newStepFilter(splitOnlySteps(onlySteps))
			}

			if grepSet || tailSet {
				indices, err := resolveStepIndices(ctx, cfg, runID, filter)
				if err != nil {
					return err
				}
				var lines []api.LogLine
				if grepSet {
					var total int64
					lines, total, err = searchLogLines(ctx, cfg, runID, grep, indices)
					if err != nil {
						return err
					}
					if total > int64(len(lines)) {
						fmt.Fprintf(cmd.ErrOrStderr(), "showing the first %d of %d matching lines\n", len(lines), total)
					}
				} else {
					lines, err = fetchLastLines(ctx, cfg, runID, indices, tail)
					if err != nil {
						return err
					}
				}
				for _, l := range lines {
					fmt.Fprintln(cmd.OutOrStdout(), formatLogLine(l, timestamps, showStep, stepNames))
					if l.Seq > after {
						after = l.Seq
					}
				}
				if grepSet || !follow {
					return nil
				}
				// --tail with -f: fall through and follow from the last seq.
			}

			for {
				// A name that matches nothing is an error right away when the
				// run has reported steps. If no steps are reported yet (a
				// pending run followed with -f) we cannot tell a typo from a
				// step that has not started, so the steps list is re-fetched
				// on every poll until the name resolves; the error is only
				// raised once the run reaches a terminal status (or, without
				// -f, immediately, since nothing will change).
				if filter != nil && (len(filter.unresolved) > 0 || !filter.fetched) {
					steps, err := fetchSteps(ctx, cfg, http.DefaultClient, runID)
					if err != nil {
						if isCancellationErr(err) {
							return nil
						}
						return err
					}
					filter.fetched = true
					filter.resolve(steps)
					if len(steps) > 0 && len(filter.unresolved) > 0 {
						return filter.unresolvedErr(steps)
					}
				}
				lines, status, err := fetchLogs(ctx, cfg, runID, after)
				if err != nil {
					// A request can fail because the context was cancelled while
					// it was in flight (e.g. the poll loop below observes
					// ctx.Done() only *between* iterations, so a cancellation
					// that lands mid-request surfaces here as a network error
					// instead). Treat that the same as the ctx.Done() case
					// below: a cancelled follow is a clean stop, not a failure.
					//
					// Discriminate on the error itself rather than on whether
					// ctx happens to be done *right now* — checking ctx.Err()
					// alone would also swallow an unrelated failure (a
					// completed non-200 response, a decode error) that merely
					// races with cancellation. net/http wraps ctx.Err() into
					// the error it returns when a request is aborted
					// mid-flight, so errors.Is sees through to it; a genuine
					// failure is never wrapped this way.
					if isCancellationErr(err) {
						return nil
					}
					return err
				}
				for _, l := range lines {
					// Filtered-out lines still advance `after` so follow mode
					// does not refetch them.
					if filter == nil || filter.match(l.StepIndex) {
						fmt.Fprintln(cmd.OutOrStdout(), formatLogLine(l, timestamps, showStep, stepNames))
					}
					if l.Seq > after {
						after = l.Seq
					}
				}
				terminal := false
				switch status {
				case api.RunSucceeded, api.RunFailed, api.RunCancelled:
					terminal = true
				}
				if filter != nil && len(filter.unresolved) > 0 && (!follow || terminal) {
					return filter.unresolvedErr(nil)
				}
				if !follow || terminal {
					return nil
				}
				select {
				case <-ctx.Done():
					return nil
				case <-time.After(300 * time.Millisecond):
				}
			}
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "follow output (poll every 300ms)")
	cmd.Flags().BoolVarP(&timestamps, "timestamps", "t", false, "prefix each line with its local HH:MM:SS timestamp")
	cmd.Flags().BoolVar(&showStep, "step", false, "prefix each line with its step name (e.g. [build])")
	cmd.Flags().IntVar(&tail, "tail", 0, "print only the last N lines (combine with -f to keep following)")
	cmd.Flags().StringVarP(&grep, "grep", "g", "", "print only lines containing TEXT (case-insensitive substring, matched by the controller; at most 1000 lines)")
	cmd.Flags().StringVar(&download, "download", "", "save the run's complete log archive (ndjson) to PATH ('-' for stdout) instead of printing logs")
	cmd.Flags().StringArrayVar(&onlySteps, "only-step", nil, "only print lines from this step (name, index, or System); repeatable or comma-separated")
	return cmd
}

// splitOnlySteps flattens repeated and comma-separated --only-step values.
func splitOnlySteps(vals []string) []string {
	var out []string
	for _, v := range vals {
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

// stepFilter selects log lines by step index. Each requested value resolves
// to one or more indices; values that do not resolve yet stay in unresolved.
type stepFilter struct {
	indices    map[int]bool
	unresolved []string
	fetched    bool // steps fetched at least once
}

func newStepFilter(values []string) *stepFilter {
	return &stepFilter{indices: map[int]bool{}, unresolved: values}
}

func (f *stepFilter) match(idx int) bool { return f.indices[idx] }

// resolve maps the still-unresolved values against steps: an exact step name
// (every index carrying it, matrix variants included), else a non-negative
// integer index, else "System" (case-insensitive) for the run-level stream.
func (f *stepFilter) resolve(steps []api.StepReport) {
	var rest []string
	for _, v := range f.unresolved {
		found := false
		for _, s := range steps {
			if s.Name == v {
				f.indices[s.Index] = true
				found = true
			}
		}
		if found {
			continue
		}
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			f.indices[n] = true
			continue
		}
		if strings.EqualFold(v, "System") {
			f.indices[-1] = true
			continue
		}
		rest = append(rest, v)
	}
	f.unresolved = rest
}

func (f *stepFilter) unresolvedErr(steps []api.StepReport) error {
	seen := map[string]bool{}
	var names []string
	for _, s := range steps {
		if s.Name != "" && !seen[s.Name] {
			seen[s.Name] = true
			names = append(names, s.Name)
		}
	}
	sort.Strings(names)
	avail := "none reported"
	if len(names) > 0 {
		avail = strings.Join(names, ", ")
	}
	return fmt.Errorf("no step matches %q (available steps: %s)", strings.Join(f.unresolved, ", "), avail)
}

// formatLogLine renders one log line with the optional timestamp and step-name
// prefixes. Order is "HH:MM:SS [step] line".
func formatLogLine(l api.LogLine, timestamps, showStep bool, stepNames map[int]string) string {
	prefix := ""
	if timestamps {
		prefix += l.Timestamp.Local().Format("15:04:05") + " "
	}
	if showStep {
		prefix += "[" + stepLabel(l.StepIndex, stepNames) + "] "
	}
	return prefix + l.Line
}

// stepLabel resolves a log line's step index to a display name: -1 is the
// run-level "System" stream; a known step index uses its name; anything else
// falls back to "step N" (mirrors the web UI's stepName lookup).
func stepLabel(idx int, stepNames map[int]string) string {
	if idx == -1 {
		return "System"
	}
	if n, ok := stepNames[idx]; ok && n != "" {
		return n
	}
	return "step " + strconv.Itoa(idx)
}

// fetchSteps fetches the run's step reports.
func fetchSteps(ctx context.Context, cfg Config, httpClient *http.Client, runID string) ([]api.StepReport, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.Server+"/api/v1/runs/"+runID+"/steps", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch steps: unexpected status %d", resp.StatusCode)
	}
	var steps []api.StepReport
	if err := json.NewDecoder(resp.Body).Decode(&steps); err != nil {
		return nil, fmt.Errorf("fetch steps: %w", err)
	}
	return steps, nil
}

// fetchStepNames fetches the run's steps and returns an index→name map.
// Best-effort: returns nil on any error (callers fall back to "step N").
func fetchStepNames(ctx context.Context, cfg Config, httpClient *http.Client, runID string) map[int]string {
	steps, err := fetchSteps(ctx, cfg, httpClient, runID)
	if err != nil {
		return nil
	}
	names := make(map[int]string, len(steps))
	for _, s := range steps {
		if _, seen := names[s.Index]; !seen { // first (non-variant) name wins
			names[s.Index] = s.Name
		}
	}
	return names
}

// fetchLogs fetches log lines after the given sequence number and the run's
// current status. Reuses the shared run-log helpers (see wait.go). The status
// fetch is best-effort: a status error yields the lines with an empty status
// (the caller's follow loop simply keeps polling), matching prior behavior.
func fetchLogs(ctx context.Context, cfg Config, runID string, after int64) ([]api.LogLine, api.RunStatus, error) {
	lines, err := fetchRunLogsAfter(ctx, cfg, http.DefaultClient, runID, after)
	if err != nil {
		return nil, "", err
	}
	run, err := getRun(ctx, cfg, http.DefaultClient, runID)
	if err != nil {
		return lines, "", nil
	}
	return lines, run.Status, nil
}
