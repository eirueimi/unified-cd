package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
)

// jobSchedulability mirrors the controller's GET /jobs/<name>/schedulability
// response.
type jobSchedulability struct {
	RequiredCaps            []string   `json:"requiredCaps"`
	Selector                []string   `json:"selector"`
	Satisfiable             bool       `json:"satisfiable"`
	Reason                  string     `json:"reason"`
	SelectorDependsOnParams bool       `json:"selectorDependsOnParams"`
	RequiredVolumes         [][]string `json:"requiredVolumes"`
	VolumesDependOnParams   bool       `json:"volumesDependOnParams"`
	IgnoredOnHost           []string   `json:"ignoredOnHost"`
}

// jobAPIPath escapes a qualified job name ("folder/leaf") for use under
// /api/v1/jobs/: every segment is percent-encoded and the slashes stay
// literal, as the controller's catch-all route expects (same as the Web UI's
// jobPath).
func jobAPIPath(name string) string {
	parts := strings.Split(name, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

func listOrNone(v []string) string {
	if len(v) == 0 {
		return "(none)"
	}
	return strings.Join(v, ", ")
}

func newJobsSchedulabilityCmd(resolve func() (Config, error), httpClient *http.Client) *cobra.Command {
	return addOutputFlag(&cobra.Command{
		Use:   "schedulability <name>",
		Short: "Check whether any registered agent can run a job (why is my run stuck Queued?)",
		Long: `Check whether any registered agent can currently run the job.

Prints the capabilities, agent labels, and agent volumes the job requires and
whether at least one registered agent provides all of them; when none does, the
reason names what is missing. The result is computed from the job definition
and the agents' registered capabilities, labels, and volumes. It does not
consider whether an agent is busy or the run's parameters.

Exits with status 0 when the job is schedulable and a non-zero status when it
is not, so it can be used in scripts.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			cfg, err := resolve()
			if err != nil {
				return err
			}
			req, err := http.NewRequestWithContext(cmd.Context(), http.MethodGet,
				cfg.Server+"/api/v1/jobs/"+jobAPIPath(args[0])+"/schedulability", nil)
			if err != nil {
				return err
			}
			req.Header.Set("Authorization", "Bearer "+cfg.Token)
			resp, err := httpClient.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("server: %s", strings.TrimSpace(string(b)))
			}
			var s jobSchedulability
			if err := json.Unmarshal(b, &s); err != nil {
				return err
			}
			if structuredOutput(cmd) {
				if err := printStructured(cmd.OutOrStdout(), outputFormat(cmd), b); err != nil {
					return err
				}
				// Keep the exit status meaningful for scripts.
				if !s.Satisfiable {
					return fmt.Errorf("job %s is not schedulable", args[0])
				}
				return nil
			}
			out := cmd.OutOrStdout()
			if s.Satisfiable {
				fmt.Fprintf(out, "Job %s: schedulable (at least one registered agent can run it)\n", args[0])
			} else {
				fmt.Fprintf(out, "Job %s: NOT schedulable\n", args[0])
				fmt.Fprintf(out, "Reason:        %s\n", s.Reason)
			}
			fmt.Fprintf(out, "Capabilities:  %s\n", listOrNone(s.RequiredCaps))
			fmt.Fprintf(out, "Agent labels:  %s\n", listOrNone(s.Selector))
			var vols []string
			for _, set := range s.RequiredVolumes {
				if len(set) == 1 {
					vols = append(vols, set[0])
				} else {
					vols = append(vols, "("+strings.Join(set, " | ")+")")
				}
			}
			fmt.Fprintf(out, "Volumes:       %s\n", listOrNone(vols))
			if s.SelectorDependsOnParams {
				fmt.Fprintln(out, "Note: some agent labels contain parameters and are only resolved when a run is triggered; they were not checked.")
			}
			if s.VolumesDependOnParams {
				fmt.Fprintln(out, "Note: some volume names contain parameters and are only resolved when a run is triggered; they were not checked.")
			}
			if len(s.IgnoredOnHost) > 0 {
				fmt.Fprintln(out, "Ignored when run on a host agent:")
				for _, p := range s.IgnoredOnHost {
					fmt.Fprintf(out, "  - %s\n", p)
				}
			}
			if !s.Satisfiable {
				return fmt.Errorf("job %s is not schedulable", args[0])
			}
			return nil
		},
	})
}

