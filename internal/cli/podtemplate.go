package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"text/tabwriter"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

func newPodTemplateCmd(resolve func() (Config, error)) *cobra.Command {
	return newPodTemplateCmdWithClient(resolve, http.DefaultClient)
}

func newPodTemplateCmdWithClient(resolve func() (Config, error), httpClient *http.Client) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "podtemplate",
		Short: "manage PodTemplates",
	}
	cmd.AddCommand(newPodTemplateListCmd(resolve, httpClient))
	cmd.AddCommand(newPodTemplateGetCmd(resolve, httpClient))
	cmd.AddCommand(newPodTemplateDeleteCmd(resolve, httpClient))
	return cmd
}

func newPodTemplateListCmd(resolve func() (Config, error), httpClient *http.Client) *cobra.Command {
	return addOutputFlag(&cobra.Command{
		Use:   "list",
		Short: "list all PodTemplates",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := resolve()
			if err != nil {
				return err
			}
			var list []api.PodTemplateMeta
			if structuredOutput(cmd) {
				var raw json.RawMessage
				if err := getJSON(cfg, httpClient, "/api/v1/pod-templates", &raw); err != nil {
					return err
				}
				return printStructuredList(cmd.OutOrStdout(), outputFormat(cmd), raw)
			}
			if err := getJSON(cfg, httpClient, "/api/v1/pod-templates", &list); err != nil {
				return err
			}
			if len(list) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "(no pod templates)")
				return nil
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "NAME\tCLASS\tUPDATED")
			for _, p := range list {
				fmt.Fprintf(tw, "%s\t%s\t%s\n", p.Name, p.Class, p.UpdatedAt.Format("2006-01-02 15:04:05"))
			}
			return tw.Flush()
		},
	})
}

func newPodTemplateGetCmd(resolve func() (Config, error), httpClient *http.Client) *cobra.Command {
	return addOutputFlag(&cobra.Command{
		Use:   "get <name>",
		Short: "show a PodTemplate as YAML with its class and the jobs that use it",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := resolve()
			if err != nil {
				return err
			}
			if structuredOutput(cmd) {
				var raw json.RawMessage
				if err := getJSON(cfg, httpClient, "/api/v1/pod-templates/"+url.PathEscape(args[0]), &raw); err != nil {
					return err
				}
				return printStructured(cmd.OutOrStdout(), outputFormat(cmd), raw)
			}
			var meta api.PodTemplateMeta
			if err := getJSON(cfg, httpClient, "/api/v1/pod-templates/"+url.PathEscape(args[0]), &meta); err != nil {
				return err
			}
			doc := exportDoc{APIVersion: "unified-cd/v1", Kind: "PodTemplate", Metadata: exportMetadata{Name: meta.Name}, Spec: meta.Spec}
			b, err := yaml.Marshal(doc)
			if err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			if _, err := w.Write(b); err != nil {
				return err
			}
			if meta.Reason != "" {
				fmt.Fprintf(w, "# class: %s (%s)\n", meta.Class, meta.Reason)
			} else {
				fmt.Fprintf(w, "# class: %s\n", meta.Class)
			}
			if meta.UsedByJobs != nil {
				fmt.Fprintf(w, "# used by %d job(s)\n", *meta.UsedByJobs)
			}
			return nil
		},
	})
}

func newPodTemplateDeleteCmd(resolve func() (Config, error), httpClient *http.Client) *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "delete <name>",
		Short: "delete a PodTemplate",
		Long: `Delete a PodTemplate. When applied jobs still name it, the command refuses
unless --yes is given, because the next run of each such job fails.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := resolve()
			if err != nil {
				return err
			}
			name := args[0]
			path := "/api/v1/pod-templates/" + url.PathEscape(name)
			var meta api.PodTemplateMeta
			if err := getJSON(cfg, httpClient, path, &meta); err != nil {
				return err
			}
			if meta.UsedByJobs != nil && *meta.UsedByJobs > 0 && !yes {
				return fmt.Errorf("PodTemplate %q is named by %d applied job(s); their next run will fail with: PodTemplate %q is not declared. Re-run with --yes to delete it anyway",
					name, *meta.UsedByJobs, name)
			}
			req, err := http.NewRequestWithContext(context.Background(), http.MethodDelete, cfg.Server+path, nil)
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
				return fmt.Errorf("server: %s", string(b))
			}
			if meta.UsedByJobs != nil {
				fmt.Fprintf(cmd.OutOrStdout(), "pod template deleted: %s (it was named by %d applied job(s))\n", name, *meta.UsedByJobs)
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "pod template deleted: %s\n", name)
			return nil
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "delete even when applied jobs still name the template")
	return cmd
}
