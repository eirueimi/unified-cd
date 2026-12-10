package cli

import (
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/eirueimi/unified-cd/internal/headercmd"
)

// headerKV is one parsed "Key: Value" extra header.
type headerKV struct {
	key, value string
}

// parseHeaders turns "Key: Value" strings into key/value pairs. The value keeps
// everything after the FIRST colon (so tokens containing ':' survive), with one
// optional leading space trimmed. Blank entries are skipped; a line with no
// colon, or an empty key, is an error.
func parseHeaders(raw []string) ([]headerKV, error) {
	var out []headerKV
	for _, h := range raw {
		if strings.TrimSpace(h) == "" {
			continue
		}
		i := strings.IndexByte(h, ':')
		if i < 0 {
			return nil, fmt.Errorf("invalid header %q: want \"Key: Value\"", h)
		}
		key := strings.TrimSpace(h[:i])
		if key == "" {
			return nil, fmt.Errorf("invalid header %q: empty key", h)
		}
		val := strings.TrimPrefix(h[i+1:], " ")
		out = append(out, headerKV{key: key, value: val})
	}
	return out, nil
}

// headerCommandOptions supplies the options for header command sources. It is
// a variable so tests can substitute a clock; production runs commands with
// the process's stdin and stderr so an interactive helper can prompt.
var headerCommandOptions = func() headercmd.Options {
	return headercmd.Options{Stdin: os.Stdin, Stderr: os.Stderr}
}

// installHeaderTransport wraps http.DefaultClient's transport so requests to
// cfg.Server carry cfg.Headers and the output of cfg.HeaderCommands. Headers
// never go to other hosts (e.g. the OIDC issuer during `login`). Commands run
// lazily on the first request, never at install time. A no-op when nothing is
// configured, so default behaviour is unchanged. Called once at startup from
// the root command's PersistentPreRunE.
func installHeaderTransport(cfg Config) error {
	kvs, err := parseHeaders(cfg.Headers)
	if err != nil {
		return err
	}
	if err := headercmd.Validate(cfg.HeaderCommands); err != nil {
		return err
	}
	if len(kvs) == 0 && len(cfg.HeaderCommands) == 0 {
		return nil
	}
	static := make([]headercmd.Static, 0, len(kvs))
	for _, kv := range kvs {
		static = append(static, headercmd.Static{Name: kv.key, Value: kv.value})
	}
	var sources []*headercmd.Source
	for _, c := range cfg.HeaderCommands {
		sources = append(sources, headercmd.NewSource(c, headerCommandOptions()))
	}
	http.DefaultClient.Transport = headercmd.NewTransport(http.DefaultClient.Transport, cfg.Server, static, sources)
	return nil
}
