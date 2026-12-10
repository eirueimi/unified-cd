package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func writeAgentConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "agent.yaml")
	require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
	return p
}

func TestAgentConfig_HeaderCommands(t *testing.T) {
	// The test binary itself is a command that is certainly on disk.
	bin, err := yaml.Marshal(os.Args[0])
	require.NoError(t, err)

	t.Run("valid", func(t *testing.T) {
		p := writeAgentConfig(t, `
headers: ["CF-Access-Client-Id: x"]
headerCommands:
  - header: Proxy-Authorization
    command: [`+string(bin)+`]
    prefix: "Bearer "
    ttl: 10m
`)
		cfg, err := LoadAgent(p)
		require.NoError(t, err)
		assert.Equal(t, []string{"CF-Access-Client-Id: x"}, cfg.Headers)
		require.Len(t, cfg.HeaderCommands, 1)
		assert.Equal(t, 10*time.Minute, cfg.HeaderCommands[0].TTL)
		assert.Equal(t, "Bearer ", cfg.HeaderCommands[0].Prefix)

		eff, err := AgentEffective(p)
		require.NoError(t, err)
		assert.Equal(t, cfg.Headers, eff.Headers)
		assert.Equal(t, cfg.HeaderCommands, eff.HeaderCommands)
	})

	t.Run("reserved static header", func(t *testing.T) {
		_, err := LoadAgent(writeAgentConfig(t, `headers: ["Authorization: x"]`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "reserved")
	})

	t.Run("malformed static header", func(t *testing.T) {
		_, err := LoadAgent(writeAgentConfig(t, `headers: ["no-colon"]`))
		require.Error(t, err)
	})

	t.Run("missing binary", func(t *testing.T) {
		_, err := LoadAgent(writeAgentConfig(t, `
headerCommands:
  - header: Proxy-Authorization
    command: [definitely-not-a-binary-xyz]
`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
		assert.Contains(t, err.Error(), "headerCommands[0] (Proxy-Authorization)")
	})

	t.Run("invalid command list", func(t *testing.T) {
		_, err := LoadAgent(writeAgentConfig(t, `
headerCommands:
  - header: Authorization
    command: [x]
`))
		require.Error(t, err)
	})

	t.Run("none configured", func(t *testing.T) {
		eff, err := AgentEffective(writeAgentConfig(t, `id: a`))
		require.NoError(t, err)
		assert.Empty(t, eff.Headers)
		assert.Empty(t, eff.HeaderCommands)
	})
}
