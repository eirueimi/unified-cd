package agent

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClient_AppendJournalAlreadyFinalized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/agents/a1/runs/r1/journal", r.URL.Path)
		_ = json.NewEncoder(w).Encode(map[string]any{"runId": "r1", "alreadyFinalized": true})
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	err := c.AppendJournal(t.Context(), "a1", "r1", api.JournalAppendRequest{})
	assert.True(t, errors.Is(err, ErrRunAlreadyFinalized), "got %v", err)
}

func TestClient_AppendJournalOKAndErrors(t *testing.T) {
	status := http.StatusNoContent
	var got api.JournalAppendRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(status)
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	req := api.JournalAppendRequest{ClaimEpoch: 2, Entries: []api.JournalEntry{{Seq: 1, Key: "k", Kind: "x", Payload: json.RawMessage(`{}`)}}}
	require.NoError(t, c.AppendJournal(t.Context(), "a1", "r1", req))
	assert.Equal(t, 2, got.ClaimEpoch)

	status = http.StatusForbidden
	err := c.AppendJournal(t.Context(), "a1", "r1", req)
	var he *HTTPError
	require.True(t, errors.As(err, &he))
	assert.Equal(t, http.StatusForbidden, he.StatusCode)
}

func TestClient_GetJournal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		_ = json.NewEncoder(w).Encode(api.JournalResponse{ClaimEpoch: 3, LogOffsets: map[string]int64{"k/stdout": 7}})
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	j, err := c.GetJournal(t.Context(), "a1", "r1")
	require.NoError(t, err)
	assert.Equal(t, 3, j.ClaimEpoch)
	assert.Equal(t, int64(7), j.LogOffsets["k/stdout"])
}

func TestClient_ListOrphanedRuns(t *testing.T) {
	var q string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q = r.URL.RawQuery
		assert.Equal(t, "/api/v1/agents/a1/runs/orphaned", r.URL.Path)
		_ = json.NewEncoder(w).Encode([]api.OrphanedRun{{RunID: "r1", Detached: true}})
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	out, err := c.ListOrphanedRuns(t.Context(), "a1", true, 5)
	require.NoError(t, err)
	require.Len(t, out, 1)
	assert.Contains(t, q, "kind=detached")
	assert.Contains(t, q, "limit=5")
}

func TestClient_TakeoverRun409(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "taken", http.StatusConflict)
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	_, err := c.TakeoverRun(t.Context(), "a1", "r1")
	assert.True(t, errors.Is(err, ErrTakeoverLost), "got %v", err)
}

func TestClient_TakeoverRunOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/agents/a1/runs/r1/takeover", r.URL.Path)
		_ = json.NewEncoder(w).Encode(api.TakeoverResponse{RunID: "r1", ClaimEpoch: 4})
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	resp, err := c.TakeoverRun(t.Context(), "a1", "r1")
	require.NoError(t, err)
	assert.Equal(t, 4, resp.ClaimEpoch)
}

func TestClient_RequeueRun(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/agents/a1/runs/r1/requeue", r.URL.Path)
		_ = json.NewEncoder(w).Encode(map[string]bool{"requeued": true})
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	ok, err := c.RequeueRun(t.Context(), "a1", "r1")
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestClient_CreateChildRunIdempotentSendsKey(t *testing.T) {
	var got api.CreateChildRunRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_ = json.NewEncoder(w).Encode(api.Run{ID: "child-1"})
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	run, err := c.CreateChildRunIdempotent(t.Context(), "a1", "p1", "job", nil, api.ClaimStep{}, "key-1")
	require.NoError(t, err)
	assert.Equal(t, "child-1", run.ID)
	assert.Equal(t, "key-1", got.IdempotencyKey)

	got = api.CreateChildRunRequest{}
	_, err = c.CreateChildRun(t.Context(), "a1", "p1", "job", nil, api.ClaimStep{})
	require.NoError(t, err)
	assert.Empty(t, got.IdempotencyKey)
}

// An append is idempotent (same key and payload), so a 401 is answered by
// discarding the credential and sending once more with a fresh one.
func TestClient_AppendJournalRetriesOnceAfter401(t *testing.T) {
	source := &invalidatingTestTokenSource{token: "access-1"}
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := NewClientWithTokenSource(srv.URL, source, srv.Client())
	require.NoError(t, c.AppendJournal(t.Context(), "a1", "r1", api.JournalAppendRequest{}))
	assert.Equal(t, 2, requests)
	assert.Equal(t, 1, source.invalidations)
}

func TestClient_HTTPErrorCarriesRetryAfter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	err := c.AppendJournal(t.Context(), "a1", "r1", api.JournalAppendRequest{})
	var he *HTTPError
	require.True(t, errors.As(err, &he))
	assert.Equal(t, http.StatusTooManyRequests, he.StatusCode)
	assert.Equal(t, 7*time.Second, he.RetryAfter)
}
