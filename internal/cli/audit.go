package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"strconv"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/spf13/cobra"
)

// newAuditCmd returns the command group for viewing the audit log.
func newAuditCmd(resolve func() (Config, error)) *cobra.Command {
	return newAuditCmdWithClient(resolve, http.DefaultClient)
}

func newAuditCmdWithClient(resolve func() (Config, error), httpClient *http.Client) *cobra.Command {
	cmd := &cobra.Command{Use: "audit", Short: "View the audit log (admin only)"}
	cmd.AddCommand(newAuditListCmdWithClient(resolve, httpClient))
	return cmd
}

// dashIfEmpty keeps an empty column visible in tab-separated output.
func dashIfEmpty(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// newAuditListCmdWithClient returns the "audit list" subcommand, printing a
// table of time, actor, action, resource, status, permission, grantedBy and actorId
// (the stable identity; actor is only a non-unique display name), newest first.
func newAuditListCmdWithClient(resolve func() (Config, error), httpClient *http.Client) *cobra.Command {
	var limit, offset int
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List recent audit log entries",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := resolve()
			if err != nil {
				return err
			}
			if offset < 0 {
				return fmt.Errorf("--offset must not be negative (got %d)", offset)
			}
			q := neturl.Values{}
			if limit > 0 {
				q.Set("limit", strconv.Itoa(limit))
			}
			if offset > 0 {
				q.Set("offset", strconv.Itoa(offset))
			}
			url := cfg.Server + "/api/v1/audit"
			if len(q) > 0 {
				url += "?" + q.Encode()
			}
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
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
				return fmt.Errorf("server error: %s", string(b))
			}
			if structuredOutput(cmd) {
				return printStructuredList(cmd.OutOrStdout(), outputFormat(cmd), b)
			}
			var list []api.AuditLog
			if err := json.Unmarshal(b, &list); err != nil {
				return err
			}
			if len(list) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "(no audit log entries)")
				return nil
			}
			for _, a := range list {
				fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n",
					a.OccurredAt.Format("2006-01-02T15:04:05Z07:00"), a.Actor, a.Action, a.Resource, a.Status,
					dashIfEmpty(a.Permission), dashIfEmpty(a.GrantedBy), dashIfEmpty(a.ActorID))
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 0, "max number of entries to show (server default: 100)")
	cmd.Flags().IntVar(&offset, "offset", 0, "skip this many of the newest entries (for paging with --limit)")
	return addOutputFlag(cmd)
}
