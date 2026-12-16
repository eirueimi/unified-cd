package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/spf13/cobra"
)

// whoamiResponse mirrors GET /api/v1/auth/me.
type whoamiResponse struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Role        string `json:"role"`
	Sub         string `json:"sub"`
	Email       string `json:"email"`
	AccountID   string `json:"accountId"`
	Permissions struct {
		Global  []string            `json:"global"`
		Folders map[string][]string `json:"folders"`
	} `json:"permissions"`
}

func newWhoamiCmd(resolve func() (Config, error)) *cobra.Command {
	return newWhoamiCmdWithClient(resolve, http.DefaultClient)
}

func newWhoamiCmdWithClient(resolve func() (Config, error), httpClient *http.Client) *cobra.Command {
	return addOutputFlag(&cobra.Command{
		Use:   "whoami",
		Short: "Show the identity and effective permissions of the current credentials",
		Long: `Ask the controller who the current token is and what it may do.

Prints the identity (name, how it authenticated, account), the legacy role if
any, and the effective permissions: those granted globally and those granted
only within a folder. The token itself is never printed.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			cfg, err := resolve()
			if err != nil {
				return err
			}
			req, err := http.NewRequestWithContext(cmd.Context(), http.MethodGet, cfg.Server+"/api/v1/auth/me", nil)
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
			if structuredOutput(cmd) {
				return printStructured(cmd.OutOrStdout(), outputFormat(cmd), b)
			}
			var me whoamiResponse
			if err := json.Unmarshal(b, &me); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Server:       %s\n", cfg.Server)
			fmt.Fprintf(out, "Name:         %s\n", dashIfEmpty(me.Name))
			fmt.Fprintf(out, "Auth method:  %s\n", dashIfEmpty(me.Kind))
			fmt.Fprintf(out, "Role:         %s\n", dashIfEmpty(me.Role))
			if me.Email != "" {
				fmt.Fprintf(out, "Email:        %s\n", me.Email)
			}
			if me.Sub != "" {
				fmt.Fprintf(out, "Subject:      %s\n", me.Sub)
			}
			if me.AccountID != "" {
				fmt.Fprintf(out, "Account ID:   %s\n", me.AccountID)
			}
			fmt.Fprintln(out)
			fmt.Fprintln(out, "SCOPE\tPERMISSIONS")
			fmt.Fprintf(out, "global\t%s\n", dashIfEmpty(strings.Join(me.Permissions.Global, ", ")))
			folders := make([]string, 0, len(me.Permissions.Folders))
			for f := range me.Permissions.Folders {
				folders = append(folders, f)
			}
			sort.Strings(folders)
			for _, f := range folders {
				fmt.Fprintf(out, "folder %s\t%s\n", f, dashIfEmpty(strings.Join(me.Permissions.Folders[f], ", ")))
			}
			return nil
		},
	})
}
