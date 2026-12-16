package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"

	"github.com/spf13/cobra"
	"sigs.k8s.io/yaml"
)

// checkOutputFormat rejects anything but table, yaml and json before any
// request is made.
func checkOutputFormat(format string) error {
	switch format {
	case "table", "yaml", "json":
		return nil
	}
	return fmt.Errorf("unsupported output format %q (use table, yaml or json)", format)
}

// addOutputFlag registers -o/--output (table|yaml|json, default table) on cmd
// and wraps its RunE so an unknown value is rejected before any request is
// made. A command reads the chosen format with outputFormat and, when it is
// not "table", prints the server's response with printStructured.
func addOutputFlag(cmd *cobra.Command) *cobra.Command {
	cmd.Flags().StringP("output", "o", "table", "output format: table, yaml or json")
	run := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if err := checkOutputFormat(outputFormat(cmd)); err != nil {
			return err
		}
		return run(cmd, args)
	}
	return cmd
}

// outputFormat returns the -o/--output value of cmd ("table" when the flag is
// not registered).
func outputFormat(cmd *cobra.Command) string {
	if f := cmd.Flags().Lookup("output"); f != nil {
		return f.Value.String()
	}
	return "table"
}

// structuredOutput reports whether cmd was asked for yaml or json.
func structuredOutput(cmd *cobra.Command) bool {
	return outputFormat(cmd) != "table"
}

// printStructured writes the server's JSON as indented JSON or as YAML.
func printStructured(w io.Writer, format string, raw []byte) error {
	if format == "yaml" {
		out, err := yaml.JSONToYAML(raw)
		if err != nil {
			return err
		}
		_, err = w.Write(out)
		return err
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		return err
	}
	buf.WriteByte('\n')
	_, err := w.Write(buf.Bytes())
	return err
}

// printStructuredList is printStructured for list responses: a JSON null (a
// nil slice on the server, or an older controller) prints as an empty list,
// so `jq '.[]'` works on it.
func printStructuredList(w io.Writer, format string, raw []byte) error {
	if t := bytes.TrimSpace(raw); len(t) == 0 || bytes.Equal(t, []byte("null")) {
		raw = []byte("[]")
	}
	return printStructured(w, format, raw)
}
