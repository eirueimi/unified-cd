package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/artifact"
	"github.com/eirueimi/unified-cd/internal/headercmd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type tokenSourceFunc func(context.Context) (string, error)

func (f tokenSourceFunc) Token(ctx context.Context) (string, error) { return f(ctx) }

type invalidatingTestTokenSource struct {
	token         string
	tokenCalls    int
	invalidations int
}

func (s *invalidatingTestTokenSource) Token(context.Context) (string, error) {
	s.tokenCalls++
	return s.token, nil
}

func (s *invalidatingTestTokenSource) Invalidate() { s.invalidations++ }

func TestClientDoesNotReplayUnauthorizedPost(t *testing.T) {
	source := &invalidatingTestTokenSource{token: "access-1"}
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	c := NewClientWithTokenSource(srv.URL, source, srv.Client())
	err := c.Register(t.Context(), api.AgentRegisterRequest{AgentID: "agent-1"})
	require.Error(t, err)
	assert.Equal(t, 1, requests)
	assert.Equal(t, 1, source.tokenCalls)
	assert.Zero(t, source.invalidations)
}

func TestClientReadsTokenForEveryRequest(t *testing.T) {
	var tokens []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokens = append(tokens, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	n := 0
	c := NewClientWithTokenSource(srv.URL, tokenSourceFunc(func(context.Context) (string, error) {
		n++
		return "access-" + strconv.Itoa(n), nil
	}), srv.Client())

	require.NoError(t, c.Register(t.Context(), api.AgentRegisterRequest{AgentID: "a"}))
	require.NoError(t, heartbeatErr(c, "a", &api.HeartbeatRequest{ActiveRunIDs: []string{}}))
	assert.Equal(t, []string{"Bearer access-1", "Bearer access-2"}, tokens)
}

func TestClient_Register(t *testing.T) {
	var got api.AgentRegisterRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer t", r.Header.Get("Authorization"))
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	require.NoError(t, c.Register(t.Context(), api.AgentRegisterRequest{AgentID: "a", Hostname: "h", OS: "linux"}))
	assert.Equal(t, "a", got.AgentID)
}

func TestClient_Heartbeat_NonEmptyActiveRuns(t *testing.T) {
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		gotBody, err = io.ReadAll(r.Body)
		require.NoError(t, err)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	require.NoError(t, heartbeatErr(c, "a1", &api.HeartbeatRequest{ActiveRunIDs: []string{"r1"}}))

	var got api.HeartbeatRequest
	require.NoError(t, json.Unmarshal(gotBody, &got))
	assert.Equal(t, []string{"r1"}, got.ActiveRunIDs)
}

func TestClient_Heartbeat_EmptyActiveRuns_SendsBody(t *testing.T) {
	var contentLength int64
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contentLength = r.ContentLength
		b, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		gotBody = b
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	require.NoError(t, heartbeatErr(c, "a1", &api.HeartbeatRequest{ActiveRunIDs: []string{}}))

	// A live agent always sends a JSON body, even for zero active runs, so the
	// controller can tell it apart from a legacy agent that sends none. With no
	// omitempty on ActiveRunIDs, the empty set serializes the field explicitly
	// (`{"activeRunIds":[]}`) and decodes back to a NON-NIL empty slice — the
	// signal the controller relies on, not just a non-zero ContentLength.
	assert.NotEqual(t, int64(0), contentLength)

	var got api.HeartbeatRequest
	require.NoError(t, json.Unmarshal(gotBody, &got))
	assert.NotNil(t, got.ActiveRunIDs)
	assert.Len(t, got.ActiveRunIDs, 0)
	assert.Contains(t, string(gotBody), `"activeRunIds":[]`)
}

func TestClient_Heartbeat_NilActiveRuns_SendsNoBody(t *testing.T) {
	var contentLength int64
	var bodyLen int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contentLength = r.ContentLength
		b, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		bodyLen = len(b)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	require.NoError(t, heartbeatErr(c, "a1", nil))

	assert.Equal(t, int64(0), contentLength)
	assert.Zero(t, bodyLen)
}

func TestClient_Claim_Empty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(api.ClaimResponse{})
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	resp, err := c.Claim(t.Context(), "a", "1s", nil, api.ClaimRequest{})
	require.NoError(t, err)
	assert.Empty(t, resp.RunID)
}

func TestClient_Claim_AlwaysSendsABody(t *testing.T) {
	var bodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		bodies = append(bodies, b)
		_ = json.NewEncoder(w).Encode(api.ClaimResponse{})
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")

	_, err := c.Claim(t.Context(), "a", "1s", nil, api.ClaimRequest{BusyVolumes: []string{"unity", "/go/cache"}, Volumes: []string{"unity", "go-cache"}})
	require.NoError(t, err)
	_, err = c.Claim(t.Context(), "a", "1s", nil, api.ClaimRequest{})
	require.NoError(t, err)
	_, err = c.ClaimDetached(t.Context(), "a", "1s", nil)
	require.NoError(t, err)

	require.Len(t, bodies, 3)
	var req api.ClaimRequest
	require.NoError(t, json.Unmarshal(bodies[0], &req))
	assert.Equal(t, []string{"unity", "/go/cache"}, req.BusyVolumes)
	assert.Equal(t, []string{"unity", "go-cache"}, req.Volumes)
	assert.JSONEq(t, `{}`, string(bodies[1]), "an idle claim sends the same shape of request, with nothing in it")
	assert.Empty(t, bodies[2], "a detached claim is not gated on volumes and sends no body")
}

func TestClient_ClaimDetached_SendsKind(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(api.ClaimResponse{})
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")

	_, err := c.ClaimDetached(t.Context(), "a", "1s", nil)
	require.NoError(t, err)
	assert.Contains(t, gotQuery, "kind=detached", "detached claim must send kind=detached")

	_, err = c.Claim(t.Context(), "a", "1s", nil, api.ClaimRequest{})
	require.NoError(t, err)
	assert.NotContains(t, gotQuery, "kind=detached", "a normal claim must not send kind=detached")
}

func TestClient_AppendLog(t *testing.T) {
	count := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count++
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	require.NoError(t, c.AppendLog(t.Context(), "a", api.LogAppendRequest{RunID: "r", StepIndex: 0, Stream: "stdout", Line: "x"}))
	assert.Equal(t, 1, count)
}

func TestClient_ReportSidecarStatus(t *testing.T) {
	var gotPath string
	var got api.SidecarStatusRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	exitCode := 3
	req := api.SidecarStatusRequest{RunID: "r1", Name: "mysql", Index: 100, Phase: "exited", ExitCode: &exitCode}
	require.NoError(t, c.ReportSidecarStatus(t.Context(), "a1", req))
	assert.Equal(t, "/api/v1/agents/a1/runs/r1/sidecars", gotPath)
	assert.Equal(t, "mysql", got.Name)
	assert.Equal(t, 100, got.Index)
	assert.Equal(t, "exited", got.Phase)
	require.NotNil(t, got.ExitCode)
	assert.Equal(t, 3, *got.ExitCode)
}

func TestClient_CreateChildRun(t *testing.T) {
	var got api.TriggerRunRequest
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&got)
		_ = json.NewEncoder(w).Encode(api.Run{ID: "run-123", Status: api.RunPending})
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	run, err := c.CreateChildRun(t.Context(), "agent-1", "parent-run-1", "hello", map[string]string{"k": "v"}, api.ClaimStep{})
	require.NoError(t, err)
	assert.Equal(t, "run-123", run.ID)
	assert.Equal(t, "/api/v1/agents/agent-1/runs/parent-run-1/children", gotPath)
	assert.Equal(t, "hello", got.JobName)
	assert.Equal(t, "v", got.Params["k"])
}

// TestClient_CreateChildRun_ParentTerminal verifies that when the parent run is
// already terminal, the controller's alreadyFinalized acknowledgement (no child
// run created) is surfaced as ErrParentRunAlreadyTerminal — not a nil error
// with an empty-ID Run, which would send ExecuteCallStep polling a nonexistent
// run ID.
func TestClient_CreateChildRun_ParentTerminal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Mirror respondRunWriteVerdict's runWriteTerminal branch.
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"runId": "parent-run-1", "alreadyFinalized": true})
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")

	run, err := c.CreateChildRun(t.Context(), "agent-1", "parent-run-1", "hello", nil, api.ClaimStep{})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrParentRunAlreadyTerminal), "want ErrParentRunAlreadyTerminal, got %v", err)
	assert.Empty(t, run.ID, "no child run is created when the parent is terminal")
}

func TestClient_GetRun(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(api.Run{ID: "run-123", Status: api.RunSucceeded})
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	run, err := c.GetRun(t.Context(), "run-123")
	require.NoError(t, err)
	assert.Equal(t, api.RunSucceeded, run.Status)
}

func TestClient_GetRunOutputs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(api.RunOutputs{RunID: "run-123", Outputs: map[string]string{"k": "v"}})
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	outputs, err := c.GetRunOutputs(t.Context(), "run-123")
	require.NoError(t, err)
	assert.Equal(t, "v", outputs["k"])
}

func TestClient_SetStepOutputs(t *testing.T) {
	var got api.SetOutputsRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	require.NoError(t, c.SetStepOutputs(t.Context(), "a", "run-1", 0, "", map[string]string{"k": "v"}))
	assert.Equal(t, "v", got.Outputs["k"])
}

func TestClient_SetRunOutputs(t *testing.T) {
	var got api.SetOutputsRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	require.NoError(t, c.SetRunOutputs(t.Context(), "a", "run-1", map[string]string{"result": "ok"}))
	assert.Equal(t, "ok", got.Outputs["result"])
}

func TestClient_AppendLogBulk(t *testing.T) {
	var got []api.LogAppendRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	lines := []api.LogAppendRequest{
		{RunID: "r", StepIndex: 0, Stream: "stdout", Line: "a"},
		{RunID: "r", StepIndex: 0, Stream: "stdout", Line: "b"},
	}
	require.NoError(t, c.AppendLogBulk(t.Context(), "agent-1", "r", 0, lines))
	require.Len(t, got, 2)
	assert.Equal(t, "a", got[0].Line)
	assert.Equal(t, "b", got[1].Line)
}

func TestClient_FetchSecrets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req api.AgentFetchSecretsRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		assert.Equal(t, "run-1", req.RunID)
		_ = json.NewEncoder(w).Encode(api.AgentFetchSecretsResponse{
			Secrets: map[string]string{"AWS_KEY": "AKID1234"},
		})
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	result, err := c.FetchSecrets(t.Context(), "a1", "run-1", []string{"AWS_KEY"})
	require.NoError(t, err)
	assert.Equal(t, "AKID1234", result["AWS_KEY"])
}

func TestClient_FetchSecrets_Empty(t *testing.T) {
	c := NewClient("http://localhost", "t")
	result, err := c.FetchSecrets(t.Context(), "a1", "run-1", nil)
	require.NoError(t, err)
	assert.Empty(t, result)
}

func TestClient_UploadArtifact_StreamsChunked(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("payload"), 0o600))

	var gotLen int64
	var extracted string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotLen = r.ContentLength // -1 for chunked (no Content-Length)
		dest := t.TempDir()
		if err := artifact.ExtractTarZstd(r.Body, dest); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		b, _ := os.ReadFile(filepath.Join(dest, "a.txt"))
		extracted = string(b)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	c := newStreamClient(srv.URL, "t")
	require.NoError(t, c.UploadArtifact(t.Context(), "run1", "art1", src))
	assert.Equal(t, int64(-1), gotLen, "body must be chunked (no Content-Length)")
	assert.Equal(t, "payload", extracted)
}

func TestClient_UploadArtifact_HTTPErrorSurfaces(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("x"), 0o600))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		http.Error(w, "boom", http.StatusBadGateway)
	}))
	defer srv.Close()

	c := newStreamClient(srv.URL, "t")
	err := c.UploadArtifact(t.Context(), "run1", "art1", src)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "502")
}

// drainRequestBody consumes a request body. A test server whose claim handler
// long-polls on r.Context() must call it first: net/http only notices that a
// client disconnected (and cancels the request context) once the body has been
// read, and Client.Claim always sends one.
func drainRequestBody(r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
}

// heartbeatErr sends a heartbeat and returns only its error.
func heartbeatErr(c *Client, agentID string, req *api.HeartbeatRequest) error {
	_, err := c.Heartbeat(context.Background(), agentID, req)
	return err
}

func TestClient_Heartbeat_ReturnsDesiredVolumes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(api.HeartbeatResponse{
			Volumes:  []api.DesiredVolume{{Name: "a", Mode: "shared", Size: "1Gi", ReclaimPolicy: "Retain"}},
			Revision: "rev1",
		})
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	got, err := c.Heartbeat(t.Context(), "a1", &api.HeartbeatRequest{ActiveRunIDs: []string{}})
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "rev1", got.Revision)
	require.Len(t, got.Volumes, 1)
	assert.Equal(t, "a", got.Volumes[0].Name)
}

// An old controller answers 204 with no body: that is "no set delivered", not
// an empty set, so the client returns nil.
func TestClient_Heartbeat_204ReturnsNilResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := newStreamClient(srv.URL, "t")
	got, err := c.Heartbeat(t.Context(), "a1", &api.HeartbeatRequest{ActiveRunIDs: []string{}})
	require.NoError(t, err)
	assert.Nil(t, got)
}

// headerTestController records the header "X-Proxy" of every request it sees.
type headerTestController struct {
	srv  *httptest.Server
	mu   sync.Mutex
	seen map[string]string // "METHOD path" -> X-Proxy value
}

func newHeaderTestServer(t *testing.T, h http.HandlerFunc) (*httptest.Server, *headerTestController) {
	t.Helper()
	rec := &headerTestController{seen: map[string]string{}}
	rec.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		rec.seen[r.Method+" "+r.URL.Path] = r.Header.Get("X-Proxy")
		rec.mu.Unlock()
		h(w, r)
	}))
	t.Cleanup(rec.srv.Close)
	return rec.srv, rec
}

func (r *headerTestController) header(key string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.seen[key]
	return v, ok
}

func headerTestSetup(t *testing.T, static []headercmd.Static) (*Client, *headerTestController, *headerTestController) {
	t.Helper()
	store, storeRec := newHeaderTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("ETag", `"e"`)
	})
	ctrl, ctrlRec := newHeaderTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/objects/presign") {
			_ = json.NewEncoder(w).Encode(api.PresignResponse{
				Mode:    api.ObjectModeDirect,
				Request: &api.PresignedRequest{Method: http.MethodPut, URL: store.URL + "/blob/x"},
			})
			return
		}
		_, _ = w.Write([]byte(`{}`))
	})
	rt := headercmd.NewTransport(http.DefaultTransport.(*http.Transport).Clone(), ctrl.URL, static, nil)
	c := NewClientWithTokenSource(ctrl.URL, staticTokenSource("tok"), &http.Client{Timeout: 60 * time.Second, Transport: rt})
	c.ObjectsHTTP = &http.Client{Transport: rt}
	return c, ctrlRec, storeRec
}

func TestClient_HeaderCommandReachesController(t *testing.T) {
	c, ctrl, store := headerTestSetup(t, []headercmd.Static{{Name: "X-Proxy", Value: "iap-token"}})

	_, err := c.Claim(t.Context(), "agent-1", "1s", nil, api.ClaimRequest{})
	require.NoError(t, err)
	v, ok := ctrl.header("POST /api/v1/agents/agent-1/claim")
	require.True(t, ok)
	assert.Equal(t, "iap-token", v)

	// The presign call goes to the controller and carries the header; the PUT to
	// the presigned URL on another host does not.
	require.NoError(t, putTestArtifact(t, c))
	v, ok = ctrl.header("POST /api/v1/runs/run-1/objects/presign")
	require.True(t, ok, "presign request reached the controller")
	assert.Equal(t, "iap-token", v)
	v, ok = store.header("PUT /blob/x")
	require.True(t, ok, "upload reached the object store")
	assert.Empty(t, v, "presigned URL must not receive the configured header")
}

func TestClient_NoHeadersConfiguredUnchanged(t *testing.T) {
	c, ctrl, store := headerTestSetup(t, nil)

	_, err := c.Claim(t.Context(), "agent-1", "1s", nil, api.ClaimRequest{})
	require.NoError(t, err)
	require.NoError(t, putTestArtifact(t, c))

	for _, rec := range []*headerTestController{ctrl, store} {
		rec.mu.Lock()
		assert.NotEmpty(t, rec.seen)
		for k, v := range rec.seen {
			assert.Empty(t, v, k)
		}
		rec.mu.Unlock()
	}
}

func putTestArtifact(t *testing.T, c *Client) error {
	t.Helper()
	key, err := artifact.ArtifactKey("run-1", "a")
	require.NoError(t, err)
	return c.ObjectsFor("run-1").Artifacts().Put(t.Context(), key, strings.NewReader("data"), 4)
}
