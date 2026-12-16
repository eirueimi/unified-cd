package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/eirueimi/unified-cd/internal/api"
)

// maxLogRangePage is the controller's per-request cap on /logs/range.
const maxLogRangePage = 10000

// logsGet performs an authenticated GET against the controller and returns
// the body of a 200 response; any other status becomes an error carrying the
// server's message.
func logsGet(ctx context.Context, cfg Config, rawURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("server: %s", strings.TrimSpace(string(b)))
	}
	return b, nil
}

// runLogsURL builds /api/v1/runs/<id>/logs/<suffix> with the given query.
func runLogsURL(cfg Config, runID, suffix string, q url.Values) string {
	u := cfg.Server + "/api/v1/runs/" + url.PathEscape(runID) + "/logs/" + suffix
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

// stepsQuery sets the controller's steps= view filter (comma-separated
// indices) when indices is non-empty.
func stepsQuery(q url.Values, indices []int) {
	if len(indices) == 0 {
		return
	}
	parts := make([]string, len(indices))
	for i, n := range indices {
		parts[i] = strconv.Itoa(n)
	}
	q.Set("steps", strings.Join(parts, ","))
}

// resolveStepIndices resolves the --only-step filter to step indices before a
// server-side view query (--tail, --grep). Unlike the streaming loop, an
// unresolvable name is an error right away: the view is computed once, so
// waiting for the step to appear would not help.
func resolveStepIndices(ctx context.Context, cfg Config, runID string, f *stepFilter) ([]int, error) {
	if f == nil {
		return nil, nil
	}
	steps, err := fetchSteps(ctx, cfg, http.DefaultClient, runID)
	if err != nil {
		return nil, err
	}
	f.fetched = true
	f.resolve(steps)
	if len(f.unresolved) > 0 {
		return nil, f.unresolvedErr(steps)
	}
	out := make([]int, 0, len(f.indices))
	for i := range f.indices {
		out = append(out, i)
	}
	sort.Ints(out)
	return out, nil
}

type logStats struct {
	Count  int64 `json:"count"`
	MinSeq int64 `json:"minSeq"`
	MaxSeq int64 `json:"maxSeq"`
}

// fetchLogStats returns the size of the (optionally step-filtered) log view.
func fetchLogStats(ctx context.Context, cfg Config, runID string, steps []int) (logStats, error) {
	q := url.Values{}
	stepsQuery(q, steps)
	b, err := logsGet(ctx, cfg, runLogsURL(cfg, runID, "stats", q))
	if err != nil {
		return logStats{}, err
	}
	var st logStats
	if err := json.Unmarshal(b, &st); err != nil {
		return logStats{}, fmt.Errorf("decode log stats: %w", err)
	}
	return st, nil
}

// fetchLogRange returns up to limit lines of the view starting at 0-based row
// offset. limit must not exceed maxLogRangePage.
func fetchLogRange(ctx context.Context, cfg Config, runID string, steps []int, offset, limit int) ([]api.LogLine, error) {
	q := url.Values{}
	q.Set("offset", strconv.Itoa(offset))
	q.Set("limit", strconv.Itoa(limit))
	stepsQuery(q, steps)
	b, err := logsGet(ctx, cfg, runLogsURL(cfg, runID, "range", q))
	if err != nil {
		return nil, err
	}
	var lines []api.LogLine
	if err := json.Unmarshal(b, &lines); err != nil {
		return nil, fmt.Errorf("decode log range: %w", err)
	}
	return lines, nil
}

// fetchLastLines returns the last n lines of the view (via stats + range) in
// order.
func fetchLastLines(ctx context.Context, cfg Config, runID string, steps []int, n int) ([]api.LogLine, error) {
	st, err := fetchLogStats(ctx, cfg, runID, steps)
	if err != nil {
		return nil, err
	}
	offset := 0
	if st.Count > int64(n) {
		offset = int(st.Count) - n
	}
	var all []api.LogLine
	for {
		page, err := fetchLogRange(ctx, cfg, runID, steps, offset+len(all), maxLogRangePage)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < maxLogRangePage {
			break
		}
	}
	// Lines may have been appended between the stats and range calls.
	if len(all) > n {
		all = all[len(all)-n:]
	}
	return all, nil
}

type logSearchResult struct {
	Total   int64 `json:"total"`
	Matches []struct {
		Row       int64 `json:"row"`
		Seq       int64 `json:"seq"`
		StepIndex int   `json:"stepIndex"`
	} `json:"matches"`
}

// searchLogLines runs the server-side search and then loads the text of the
// matching lines. The search endpoint returns only row numbers, so the lines
// themselves come from /logs/range windows that cover the matches. It returns
// the lines in log order and the total number of matches on the server (which
// may exceed the number of lines returned: the server caps results at 1000).
func searchLogLines(ctx context.Context, cfg Config, runID, query string, steps []int) ([]api.LogLine, int64, error) {
	q := url.Values{}
	q.Set("q", query)
	stepsQuery(q, steps)
	b, err := logsGet(ctx, cfg, runLogsURL(cfg, runID, "search", q))
	if err != nil {
		return nil, 0, err
	}
	var res logSearchResult
	if err := json.Unmarshal(b, &res); err != nil {
		return nil, 0, fmt.Errorf("decode log search: %w", err)
	}
	var out []api.LogLine
	for i := 0; i < len(res.Matches); {
		start := res.Matches[i].Row
		// Extend the window over every match that fits in one range page.
		j := i
		for j < len(res.Matches) && res.Matches[j].Row-start < maxLogRangePage {
			j++
		}
		span := res.Matches[j-1].Row - start + 1
		page, err := fetchLogRange(ctx, cfg, runID, steps, int(start), int(span))
		if err != nil {
			return nil, 0, err
		}
		bySeq := make(map[int64]api.LogLine, len(page))
		for _, l := range page {
			bySeq[l.Seq] = l
		}
		for _, m := range res.Matches[i:j] {
			if l, ok := bySeq[m.Seq]; ok {
				out = append(out, l)
			}
		}
		i = j
	}
	return out, res.Total, nil
}

// downloadLogArchive saves the run's ndjson log archive to dest ("-" writes to
// w). A partially written file is removed on failure.
func downloadLogArchive(ctx context.Context, cfg Config, runID, dest string, w, info io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, runLogsURL(cfg, runID, "archive", nil), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("no log archive for run %s yet: logs are archived after the run finishes (or the run does not exist); `unified-cli logs %s` still prints the live logs", runID, runID)
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("server: %s", strings.TrimSpace(string(b)))
	}
	if dest == "-" {
		_, err := io.Copy(w, resp.Body)
		return err
	}
	// Write to a temp file in the destination directory and rename, so a
	// failed download never leaves a truncated file at dest.
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".logs-archive-*")
	if err != nil {
		return err
	}
	n, err := io.Copy(tmp, resp.Body)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), dest); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	fmt.Fprintf(info, "wrote %d bytes to %s\n", n, dest)
	return nil
}

var errLogsFlagConflict = errors.New("invalid flag combination")

// validateLogsFlags rejects flag combinations that have no sensible meaning.
func validateLogsFlags(follow bool, tail int, tailSet bool, grep string, grepSet bool, download string, downloadSet bool, other []string) error {
	if tailSet && tail < 1 {
		return fmt.Errorf("--tail must be at least 1 (got %d)", tail)
	}
	if grepSet && grep == "" {
		return errors.New("--grep needs a non-empty search text")
	}
	if downloadSet && download == "" {
		return errors.New("--download needs a file path (use - for stdout)")
	}
	if downloadSet && (follow || tailSet || grepSet || len(other) > 0) {
		return fmt.Errorf("%w: --download saves the whole archive and cannot be combined with -f, --tail, --grep, --only-step, -t or --step", errLogsFlagConflict)
	}
	if grepSet && (follow || tailSet) {
		return fmt.Errorf("%w: --grep cannot be combined with -f or --tail", errLogsFlagConflict)
	}
	return nil
}
