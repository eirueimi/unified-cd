package k8sagent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	agentlib "github.com/eirueimi/unified-cd/internal/agent"
	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// durableServer is a minimal controller for a durable claim: it records every
// journal entry the agent appends and can refuse ownership (403) at the first
// row of a given kind, as the controller does after a takeover.
type durableServer struct {
	mu       sync.Mutex
	entries  []api.JournalEntry
	rejectAt string // journal kind to answer 403 to; "" accepts everything
	client   *agentlib.Client
	finished []api.RunStatus
}

func newDurableServer(t *testing.T, agentID, runID string) *durableServer {
	t.Helper()
	s := &durableServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/agents/"+agentID+"/runs/"+runID+"/journal", func(w http.ResponseWriter, r *http.Request) {
		var req api.JournalAppendRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, e := range req.Entries {
			if s.rejectAt != "" && e.Kind == s.rejectAt {
				w.WriteHeader(http.StatusForbidden)
				return
			}
		}
		s.entries = append(s.entries, req.Entries...)
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("POST /api/v1/agents/"+agentID+"/runs/"+runID+"/finish", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.mu.Lock()
		s.finished = append(s.finished, api.RunStatus(body["status"]))
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/v1/runs/"+runID, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(api.Run{ID: runID, Status: api.RunRunning, ClaimedBy: agentID, Durable: true})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	s.client = agentlib.NewClient(srv.URL, "tok")
	return s
}

func (s *durableServer) keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, e := range s.entries {
		out = append(out, e.Key)
	}
	return out
}

func durableClaim(runID string) api.ClaimResponse {
	return api.ClaimResponse{
		RunID: runID, JobName: "durable", Durable: true, ClaimEpoch: 0,
		Stages: []api.ClaimStage{{Step: &api.ClaimStep{Index: 0, StageIndex: 0, Name: "build", Run: "echo hi"}}},
	}
}

func TestExecuteRun_DurableJournalsPodReadyBeforeFirstStep(t *testing.T) {
	const agentID, runID = "k8s-dur-1", "run-dur-1"
	s := newDurableServer(t, agentID, runID)
	pm := &fakePM{}
	a := &K8sAgent{cfg: Config{AgentID: agentID, Namespace: "ci", PodImage: "ubuntu:22.04", AgentName: "agent-a"}, client: s.client, pm: pm, exec: &fakeExec{}, podBindings: newPodBindingSet()}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	a.executeRun(ctx, durableClaim(runID))

	keys := s.keys()
	require.GreaterOrEqual(t, len(keys), 2, "journal keys: %v", keys)
	assert.Equal(t, "run/pod-ready", keys[0], "claim (seq 0) is the controller's; pod-ready is the agent's first row")
	assert.Equal(t, "run/start", keys[1])

	s.mu.Lock()
	first := s.entries[0]
	s.mu.Unlock()
	assert.Equal(t, int64(1), first.Seq, "a fresh claim appends from seq 1")
	var rec podReadyRecord
	require.NoError(t, json.Unmarshal(first.Payload, &rec))
	assert.Equal(t, pm.createdNm, rec.PodName)
	assert.Equal(t, "fake-uid-1", rec.PodUID)
	assert.False(t, rec.Pooled)
	assert.NotEmpty(t, rec.MountPath)
	assert.False(t, rec.ClaimSince.IsZero())
}

func TestExecuteRun_StoppedSkipsPodDeleteAndVolumeRelease(t *testing.T) {
	const agentID, runID = "k8s-dur-2", "run-dur-2"
	s := newDurableServer(t, agentID, runID)
	s.rejectAt = "step" // ownership lost at the first step's start row
	pm := &fakePM{}
	a := &K8sAgent{cfg: Config{AgentID: agentID, Namespace: "ci", PodImage: "ubuntu:22.04", AgentName: "agent-a"}, client: s.client, pm: pm, exec: &fakeExec{}, podBindings: newPodBindingSet()}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	a.executeRun(ctx, durableClaim(runID))

	pm.mu.Lock()
	defer pm.mu.Unlock()
	assert.Empty(t, pm.deleted, "a taken-over run's pod must not be deleted")
	s.mu.Lock()
	defer s.mu.Unlock()
	assert.Empty(t, s.finished, "the old owner writes nothing more")
}

func TestExecuteRun_NonDurableDeletesPodAsBefore(t *testing.T) {
	const agentID, runID = "k8s-dur-3", "run-dur-3"
	s := newDurableServer(t, agentID, runID)
	pm := &fakePM{}
	a := &K8sAgent{cfg: Config{AgentID: agentID, Namespace: "ci", PodImage: "ubuntu:22.04"}, client: s.client, pm: pm, exec: &fakeExec{}, podBindings: newPodBindingSet()}
	c := durableClaim(runID)
	c.Durable = false

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	a.executeRun(ctx, c)

	assert.Empty(t, s.keys(), "a non-durable run journals nothing")
	pm.mu.Lock()
	defer pm.mu.Unlock()
	assert.Len(t, pm.deleted, 1)
}
