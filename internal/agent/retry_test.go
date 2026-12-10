package agent

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRetryUntilSuccess_SucceedsImmediately(t *testing.T) {
	calls := 0
	retryUntilSuccess(t.Context(), func(_ context.Context) error {
		calls++
		return nil
	})
	assert.Equal(t, 1, calls)
}

func TestRetryUntilSuccess_SucceedsAfterRetries(t *testing.T) {
	calls := 0
	retryUntilSuccess(t.Context(), func(_ context.Context) error {
		calls++
		if calls < 2 {
			return errors.New("temporary")
		}
		return nil
	})
	assert.Equal(t, 2, calls)
}

func TestRetryUntilSuccess_StopsOn4xx(t *testing.T) {
	calls := 0
	retryUntilSuccess(t.Context(), func(_ context.Context) error {
		calls++
		return &HTTPError{StatusCode: 404, Body: "not found"}
	})
	assert.Equal(t, 1, calls) // 4xx should not be retried
}

func TestRetryUntilSuccess_StopsOnRejectedCredentialRequest(t *testing.T) {
	oldInitial, oldMax := RetryInitialWait, RetryMaxWait
	RetryInitialWait, RetryMaxWait = time.Millisecond, time.Millisecond
	t.Cleanup(func() { RetryInitialWait, RetryMaxWait = oldInitial, oldMax })
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	calls := 0
	retryUntilSuccess(ctx, func(_ context.Context) error {
		calls++
		return &credentialRequestError{status: 401}
	})
	assert.Equal(t, 1, calls)
}

func TestRetryUntilSuccess_StopsOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	retryUntilSuccess(ctx, func(_ context.Context) error {
		calls++
		return errors.New("always fail")
	})
	assert.GreaterOrEqual(t, calls, 1)
}

func TestFetchSecretsWithRetry_RetriesTransientThenSucceeds(t *testing.T) {
	oldWait := RetryInitialWait
	RetryInitialWait = time.Millisecond
	t.Cleanup(func() { RetryInitialWait = oldWait })

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1: // transport error: drop the connection without answering
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		case 2:
			http.Error(w, "bad gateway", http.StatusBadGateway)
		default:
			_, _ = w.Write([]byte(`{"secrets":{"TOKEN":"v"}}`))
		}
	}))
	t.Cleanup(srv.Close)

	got, err := fetchSecretsWithRetry(t.Context(), NewClient(srv.URL, "tok"), "agent-1", "run-1", []string{"TOKEN"})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"TOKEN": "v"}, got)
	assert.Equal(t, int32(3), calls.Load())
}

func TestFetchSecretsWithRetry_PermanentAndBounded(t *testing.T) {
	oldWait := RetryInitialWait
	RetryInitialWait = time.Millisecond
	t.Cleanup(func() { RetryInitialWait = oldWait })

	var calls atomic.Int32
	status := http.StatusNotFound
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "x", status)
	}))
	t.Cleanup(srv.Close)
	c := NewClient(srv.URL, "tok")

	_, err := fetchSecretsWithRetry(t.Context(), c, "agent-1", "run-1", []string{"TOKEN"})
	require.Error(t, err)
	assert.Equal(t, int32(1), calls.Load(), "a 4xx answer is not retried")

	calls.Store(0)
	status = http.StatusServiceUnavailable
	_, err = fetchSecretsWithRetry(t.Context(), c, "agent-1", "run-1", []string{"TOKEN"})
	require.Error(t, err)
	assert.Equal(t, int32(fetchSecretsAttempts), calls.Load(), "a persistent 5xx stops after the bound")
}
