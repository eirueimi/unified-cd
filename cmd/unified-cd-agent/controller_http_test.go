package main

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/eirueimi/unified-cd/internal/headercmd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewControllerClients_HeadersOnlyToController(t *testing.T) {
	var mu sync.Mutex
	got := map[string]string{}
	handler := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			got[name] = r.Header.Get("X-Proxy")
			mu.Unlock()
		})
	}
	ctrl := httptest.NewServer(handler("controller"))
	defer ctrl.Close()
	other := httptest.NewServer(handler("other"))
	defer other.Close()

	cc, err := newControllerClients(ctrl.URL, []string{"X-Proxy: v"}, nil, nil)
	require.NoError(t, err)

	for _, client := range []*http.Client{cc.API, cc.Objects} {
		for _, u := range []string{ctrl.URL, other.URL} {
			resp, err := client.Get(u)
			require.NoError(t, err)
			resp.Body.Close()
		}
		mu.Lock()
		assert.Equal(t, "v", got["controller"])
		assert.Empty(t, got["other"])
		got = map[string]string{}
		mu.Unlock()
	}
}

func TestNewControllerClients_Timeouts(t *testing.T) {
	cc, err := newControllerClients("https://controller.example", nil, nil, nil)
	require.NoError(t, err)
	assert.NotZero(t, cc.API.Timeout)
	assert.Zero(t, cc.Objects.Timeout, "object transfers have no overall timeout")
}

func TestNewControllerClients_RejectsBadConfig(t *testing.T) {
	_, err := newControllerClients("https://c.example", []string{"no-colon"}, nil, nil)
	require.Error(t, err)
	_, err = newControllerClients("https://c.example", nil, []headercmd.Command{{Header: "Authorization", Command: []string{"x"}}}, nil)
	require.Error(t, err)
}
