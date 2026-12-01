package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A discovery failure at first use must not be cached forever: a later call
// after the retry interval re-discovers, and calls within the interval do not
// hit the IdP again.
func TestVerifierProvider_RetriesAfterDiscoveryFailure(t *testing.T) {
	var hits atomic.Int32
	var healthy atomic.Bool
	var issuer string
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		if !healthy.Load() {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":   issuer,
			"jwks_uri": issuer + "/jwks",
		})
	})
	idp := httptest.NewServer(mux)
	defer idp.Close()
	issuer = idp.URL

	now := time.Unix(1_700_000_000, 0)
	var mu sync.Mutex
	s := &Server{oidcCfg: &OIDCConfig{Issuer: issuer}}
	s.clock = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }

	_, err := s.verifierProvider()
	require.Error(t, err)
	assert.EqualValues(t, 1, hits.Load())

	// Within the interval: no new IdP request, same failure.
	advance(oidcVerifierRetryInterval / 2)
	_, err = s.verifierProvider()
	require.Error(t, err)
	assert.EqualValues(t, 1, hits.Load())

	// IdP recovers; after the interval the next call succeeds.
	healthy.Store(true)
	advance(oidcVerifierRetryInterval)
	p, err := s.verifierProvider()
	require.NoError(t, err)
	require.NotNil(t, p)
	assert.EqualValues(t, 2, hits.Load())

	// Success is cached for good.
	advance(24 * time.Hour)
	p2, err := s.verifierProvider()
	require.NoError(t, err)
	assert.Same(t, p, p2)
	assert.EqualValues(t, 2, hits.Load())
}

func TestVerifierProvider_ConcurrentCallsAreSafe(t *testing.T) {
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer idp.Close()
	s := &Server{oidcCfg: &OIDCConfig{Issuer: idp.URL}}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = s.verifierProvider() }()
	}
	wg.Wait()
}
