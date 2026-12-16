package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/spf13/cobra"
)

// newTokenCmd returns the command group for managing PATs.
func newTokenCmd(resolve func() (Config, error)) *cobra.Command {
	return newTokenCmdWithClient(resolve, http.DefaultClient)
}

// newTokenCmdWithClient is newTokenCmd with an injectable HTTP client (for tests).
func newTokenCmdWithClient(resolve func() (Config, error), httpClient *http.Client) *cobra.Command {
	cmd := &cobra.Command{Use: "token", Short: "Manage Personal Access Tokens"}
	cmd.AddCommand(newTokenCreateCmd(resolve, httpClient))
	cmd.AddCommand(newTokenListCmd(resolve, httpClient))
	cmd.AddCommand(newTokenDeleteCmd(resolve, httpClient))
	return cmd
}

// newTokenCreateCmd returns the subcommand for creating a new PAT.
func newTokenCreateCmd(resolve func() (Config, error), httpClient *http.Client) *cobra.Command {
	var expiresIn string
	var role string
	var permissions []string
	var enrollLabels []string
	var account string
	cmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a new Personal Access Token",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := resolve()
			if err != nil {
				return err
			}
			body, _ := json.Marshal(api.CreatePATRequest{Name: args[0], ExpiresIn: expiresIn, Role: role, Permissions: permissions, EnrollLabels: enrollLabels, Account: account})
			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, cfg.Server+"/api/v1/tokens", bytes.NewReader(body))
			if err != nil {
				return err
			}
			req.Header.Set("Authorization", "Bearer "+cfg.Token)
			req.Header.Set("Content-Type", "application/json")
			resp, err := httpClient.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("server error: %s", string(b))
			}
			var result api.CreatePATResponse
			if err := json.Unmarshal(b, &result); err != nil {
				return err
			}
			if len(enrollLabels) > 0 && len(result.EnrollLabels) == 0 {
				// An older controller ignores "enrollLabels" and mints an unbounded token.
				const refusal = "the server does not support --enroll-label"
				if err := revokeToken(cmd.Context(), httpClient, cfg, result.ID); err != nil {
					return fmt.Errorf("%s; the token (ID %s) could not be revoked: %v; revoke it manually (unified-cd token delete %s) and upgrade the controller", refusal, result.ID, err, result.ID)
				}
				return fmt.Errorf("%s; the token was revoked; upgrade the controller", refusal)
			}
			narrowed := false
			if len(permissions) > 0 {
				const refusal = "the server does not support --permission (it ignored the requested permissions)"
				switch {
				case len(result.Permissions) == 0:
					// An older controller ignores "permissions" and mints a token
					// with the creator's full role. Revoke it; never print the secret.
					if err := revokeToken(cmd.Context(), httpClient, cfg, result.ID); err != nil {
						return fmt.Errorf("%s; the token (ID %s) could not be revoked: %v; revoke it manually (unified-cd token delete %s) and upgrade the controller", refusal, result.ID, err, result.ID)
					}
					return fmt.Errorf("%s; the token was revoked; upgrade the controller", refusal)
				case !isSubsetOf(result.Permissions, permissions):
					const foreign = "the server returned permissions that were not requested"
					if err := revokeToken(cmd.Context(), httpClient, cfg, result.ID); err != nil {
						return fmt.Errorf("%s; the token (ID %s) could not be revoked: %v; revoke it manually (unified-cd token delete %s)", foreign, result.ID, err, result.ID)
					}
					return fmt.Errorf("%s; the token was revoked", foreign)
				default:
					// A PAT creator gets requested ∩ its own ceiling.
					narrowed = !isSubsetOf(permissions, result.Permissions)
				}
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Token created (shown only once):\n\n  %s\n\nName: %s  ID: %s  Role: %s\n", result.Token, result.Name, result.ID, result.Role)
			if len(result.Permissions) > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "Permissions: %s\n", strings.Join(result.Permissions, ", "))
			}
			if len(result.EnrollLabels) > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "Enroll labels: %s\n", strings.Join(result.EnrollLabels, ", "))
			}
			if narrowed {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: the token was narrowed to the permissions you hold: %s\n", strings.Join(result.Permissions, ", "))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&account, "account", "", "create the token for this service account (default: your own account)")
	cmd.Flags().StringVar(&expiresIn, "expires-in", "", "expiry duration (e.g. 720h, 8760h)")
	cmd.Flags().StringVar(&role, "role", "", "role ceiling for the token: admin, developer, or viewer (must not exceed your global role)")
	cmd.Flags().StringArrayVar(&permissions, "permission", nil, "permission ceiling for the token, e.g. job.read (repeatable; you must hold each one; cannot be combined with --role)")
	cmd.Flags().StringArrayVar(&enrollLabels, "enroll-label", nil, "label bound for an enrollment-only token: the enrollment tokens it creates may carry only these labels (repeatable; requires --permission agent.enroll)")
	return cmd
}

// newTokenListCmd returns the subcommand for listing PATs.
func newTokenListCmd(resolve func() (Config, error), httpClient *http.Client) *cobra.Command {
	return addOutputFlag(&cobra.Command{
		Use:   "list",
		Short: "List Personal Access Tokens",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := resolve()
			if err != nil {
				return err
			}
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, cfg.Server+"/api/v1/tokens", nil)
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
			var list []api.PATMeta
			if err := json.Unmarshal(b, &list); err != nil {
				return err
			}
			if len(list) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "(no tokens)")
				return nil
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 8, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tNAME\tACCOUNT\tCEILING\tEXPIRES\tCREATED")
			for _, t := range list {
				ceiling := t.Role
				if len(t.Permissions) > 0 {
					ceiling = strings.Join(t.Permissions, ",")
				}
				if len(t.EnrollLabels) > 0 {
					ceiling += " enroll-labels=" + strings.Join(t.EnrollLabels, ",")
				}
				created := t.CreatedAt.Format("2006-01-02")
				if t.CreatedBy != "" {
					created += " by " + t.CreatedBy
				}
				expires := "never"
				if t.ExpiresAt != nil {
					expires = t.ExpiresAt.Format(time.DateOnly)
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", t.ID, t.Name, t.Account, ceiling, expires, created)
			}
			return tw.Flush()
		},
	})
}

// newTokenDeleteCmd returns the subcommand for deleting (revoking) a PAT.
func newTokenDeleteCmd(resolve func() (Config, error), httpClient *http.Client) *cobra.Command {
	return &cobra.Command{
		Use:   "delete <id>",
		Short: "Revoke a Personal Access Token",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := resolve()
			if err != nil {
				return err
			}
			req, err := http.NewRequestWithContext(context.Background(), http.MethodDelete, cfg.Server+"/api/v1/tokens/"+args[0], nil)
			if err != nil {
				return err
			}
			req.Header.Set("Authorization", "Bearer "+cfg.Token)
			resp, err := httpClient.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				b, _ := io.ReadAll(resp.Body)
				return fmt.Errorf("server error: %s", string(b))
			}
			fmt.Fprintf(cmd.OutOrStdout(), "token %q revoked\n", args[0])
			return nil
		},
	}
}

// isSubsetOf reports whether every element of a is in b.
func isSubsetOf(a, b []string) bool {
	in := make(map[string]bool, len(b))
	for _, v := range b {
		in[v] = true
	}
	for _, v := range a {
		if !in[v] {
			return false
		}
	}
	return true
}

// revokeToken deletes the PAT with the given ID.
func revokeToken(ctx context.Context, httpClient *http.Client, cfg Config, id string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, cfg.Server+"/api/v1/tokens/"+id, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("server error: %s", strings.TrimSpace(string(b)))
	}
	return nil
}
