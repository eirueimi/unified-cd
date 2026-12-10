// Package headercmd runs operator-configured commands whose output is sent as
// an HTTP header (for example a Google IAP ID token), with caching and
// single-flight refresh.
package headercmd

import (
	"fmt"
	"net/textproto"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"
)

// Command is one headerCommands entry. The command's stdout, prefixed with
// Prefix, becomes the value of Header.
type Command struct {
	Header  string        `yaml:"header"`
	Command []string      `yaml:"command"`
	Prefix  string        `yaml:"prefix"`
	TTL     time.Duration `yaml:"ttl"`
	Timeout time.Duration `yaml:"timeout"`
}

// Defaults applied by NewSource when TTL or Timeout is zero.
const (
	DefaultTTL     = 5 * time.Minute
	DefaultTimeout = 30 * time.Second
)

var reserved = map[string]bool{
	"Authorization":     true,
	"Host":              true,
	"Content-Length":    true,
	"Transfer-Encoding": true,
	"Connection":        true,
}

// ValidateStaticName rejects header names that must never be set from
// configuration because they carry unified-cd's own credentials or control
// message framing.
func ValidateStaticName(name string) error {
	if reserved[textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(name))] {
		return fmt.Errorf("header %q is reserved and cannot be configured", name)
	}
	return nil
}

// Validate checks a headerCommands list.
func Validate(cmds []Command) error {
	seen := map[string]bool{}
	for i, c := range cmds {
		if c.Header == "" {
			return fmt.Errorf("headerCommands[%d]: header is required", i)
		}
		if !httpguts.ValidHeaderFieldName(c.Header) {
			return fmt.Errorf("headerCommands[%d]: %q is not a valid HTTP header name", i, c.Header)
		}
		if err := ValidateStaticName(c.Header); err != nil {
			return fmt.Errorf("headerCommands[%d]: %w", i, err)
		}
		canon := textproto.CanonicalMIMEHeaderKey(c.Header)
		if seen[canon] {
			return fmt.Errorf("headerCommands[%d]: duplicate header %q", i, c.Header)
		}
		seen[canon] = true
		if len(c.Command) == 0 || c.Command[0] == "" {
			return fmt.Errorf("headerCommands[%d] (%s): command is required", i, c.Header)
		}
		if c.TTL < 0 {
			return fmt.Errorf("headerCommands[%d] (%s): ttl must not be negative", i, c.Header)
		}
		if c.Timeout < 0 {
			return fmt.Errorf("headerCommands[%d] (%s): timeout must not be negative", i, c.Header)
		}
	}
	return nil
}
