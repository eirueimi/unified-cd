package config_test

import (
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sessionLifetimeOIDC = "oidc:\n  issuer: https://idp.example.com\n  clientId: c\n"

func TestControllerConfig_SessionMaxLifetime(t *testing.T) {
	t.Run("default is 168h", func(t *testing.T) {
		eff, err := config.ControllerEffective(writeFile(t, sessionLifetimeOIDC))
		require.NoError(t, err)
		assert.Equal(t, 168*time.Hour, eff.OIDC.SessionMaxLifetimeValue())
		assert.Equal(t, config.DefaultSessionMaxLifetime, eff.OIDC.SessionMaxLifetimeValue())
	})
	t.Run("yaml", func(t *testing.T) {
		eff, err := config.ControllerEffective(writeFile(t, sessionLifetimeOIDC+"  sessionMaxLifetime: 72h\n"))
		require.NoError(t, err)
		assert.Equal(t, 72*time.Hour, eff.OIDC.SessionMaxLifetimeValue())
	})
	t.Run("env without a file", func(t *testing.T) {
		t.Setenv("UNIFIED_OIDC_ISSUER", "https://idp.example.com")
		t.Setenv("UNIFIED_OIDC_CLIENT_ID", "c")
		t.Setenv("UNIFIED_OIDC_SESSION_MAX_LIFETIME", "48h")
		eff, err := config.ControllerEffective("")
		require.NoError(t, err)
		assert.Equal(t, 48*time.Hour, eff.OIDC.SessionMaxLifetimeValue())
	})
	t.Run("file overrides env", func(t *testing.T) {
		t.Setenv("UNIFIED_OIDC_SESSION_MAX_LIFETIME", "48h")
		eff, err := config.ControllerEffective(writeFile(t, sessionLifetimeOIDC+"  sessionMaxLifetime: 72h\n"))
		require.NoError(t, err)
		assert.Equal(t, 72*time.Hour, eff.OIDC.SessionMaxLifetimeValue())
	})
	t.Run("env applies to an oidc block from the file", func(t *testing.T) {
		t.Setenv("UNIFIED_OIDC_SESSION_MAX_LIFETIME", "48h")
		eff, err := config.ControllerEffective(writeFile(t, sessionLifetimeOIDC))
		require.NoError(t, err)
		assert.Equal(t, 48*time.Hour, eff.OIDC.SessionMaxLifetimeValue())
	})
	t.Run("exactly 1h is accepted", func(t *testing.T) {
		eff, err := config.ControllerEffective(writeFile(t, sessionLifetimeOIDC+"  sessionMaxLifetime: 1h\n"))
		require.NoError(t, err)
		assert.Equal(t, time.Hour, eff.OIDC.SessionMaxLifetimeValue())
	})
	t.Run("below 1h is rejected", func(t *testing.T) {
		for _, v := range []string{"59m", "0s", "-24h"} {
			_, err := config.ControllerEffective(writeFile(t, sessionLifetimeOIDC+"  sessionMaxLifetime: "+v+"\n"))
			require.Error(t, err, v)
			assert.Contains(t, err.Error(), "sessionMaxLifetime")
		}
	})
	t.Run("a bare integer is rejected", func(t *testing.T) {
		_, err := config.ControllerEffective(writeFile(t, sessionLifetimeOIDC+"  sessionMaxLifetime: 0\n"))
		require.Error(t, err)
	})
	t.Run("env below 1h or malformed is rejected", func(t *testing.T) {
		for _, v := range []string{"30m", "soon"} {
			t.Setenv("UNIFIED_OIDC_SESSION_MAX_LIFETIME", v)
			_, err := config.ControllerEffective("")
			require.Error(t, err, v)
			assert.Contains(t, err.Error(), "UNIFIED_OIDC_SESSION_MAX_LIFETIME")
		}
	})
}

func TestControllerConfig_SessionMaxLifetime_EnvOIDCWithFile(t *testing.T) {
	envOIDC := func(t *testing.T) {
		t.Setenv("UNIFIED_OIDC_ISSUER", "https://idp.example.com")
		t.Setenv("UNIFIED_OIDC_CLIENT_ID", "c")
		t.Setenv("UNIFIED_OIDC_SESSION_MAX_LIFETIME", "8h")
	}
	t.Run("env OIDC, file without an oidc block", func(t *testing.T) {
		envOIDC(t)
		eff, err := config.ControllerEffective(writeFile(t, "addr: \":8080\"\n"))
		require.NoError(t, err)
		assert.Equal(t, 8*time.Hour, eff.OIDC.SessionMaxLifetimeValue())
	})
	t.Run("env OIDC, file oidc block without the key", func(t *testing.T) {
		envOIDC(t)
		eff, err := config.ControllerEffective(writeFile(t, "oidc:\n  rolesClaim: roles\n"))
		require.NoError(t, err)
		assert.Equal(t, 8*time.Hour, eff.OIDC.SessionMaxLifetimeValue())
	})
	t.Run("env OIDC, file oidc block with the key", func(t *testing.T) {
		envOIDC(t)
		eff, err := config.ControllerEffective(writeFile(t, "oidc:\n  sessionMaxLifetime: 72h\n"))
		require.NoError(t, err)
		assert.Equal(t, 72*time.Hour, eff.OIDC.SessionMaxLifetimeValue())
	})
	t.Run("env lifetime only, no OIDC anywhere", func(t *testing.T) {
		t.Setenv("UNIFIED_OIDC_SESSION_MAX_LIFETIME", "8h")
		eff, err := config.ControllerEffective(writeFile(t, "addr: \":8080\"\n"))
		require.NoError(t, err)
		assert.Nil(t, eff.OIDC)
	})
}
