package agent

import "sync"

// RunSet is a small mutex-guarded set of active run IDs. Both the host agent
// (agent.go) and the k8s agent (internal/k8sagent/agent.go, via this
// exported type) use one to track which runs are currently executing in this
// process, so the periodic heartbeat can carry them to the controller — the
// foundation for the controller's lost-claim reconcile: a live agent that
// heartbeats with an empty active set (or without a given run) is a
// candidate for reclaiming orphaned claims.
//
// Each Add stamps the entry with a new generation. A durable run can be driven
// twice in one process for a moment (a driver that was superseded has not
// noticed yet while a newer driver of the same run already started), so the
// k8s agent removes its entry with RemoveIf and the generation Add returned:
// the superseded driver's cleanup then leaves the newer driver's entry alone.
type RunSet struct {
	mu  sync.Mutex
	m   map[string]uint64
	gen uint64
}

// NewRunSet returns an empty RunSet ready to use.
func NewRunSet() *RunSet {
	return &RunSet{m: make(map[string]uint64)}
}

// Add records id as active and returns the entry's generation.
func (s *RunSet) Add(id string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gen++
	s.m[id] = s.gen
	return s.gen
}

// Has reports whether id is active.
func (s *RunSet) Has(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.m[id]
	return ok
}

// RemoveIf drops id only while its entry is still generation gen (the one the
// caller's Add returned), and then calls also (may be nil) under the set's
// lock, so a newer Add of the same id cannot interleave with also. It reports
// whether the entry was removed.
func (s *RunSet) RemoveIf(id string, gen uint64, also func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.m[id]; !ok || cur != gen {
		return false
	}
	delete(s.m, id)
	if also != nil {
		also()
	}
	return true
}

// Remove drops id from the active set. Safe to call even if id was never
// added (e.g. a defer'd Remove after Add failed for some other reason).
func (s *RunSet) Remove(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, id)
}

// Snapshot returns the current active IDs as a new, non-nil slice — empty
// (not nil) when no runs are active, so a heartbeat provider built on top of
// Snapshot always sends a body (see Client.Heartbeat).
func (s *RunSet) Snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.m))
	for id := range s.m {
		out = append(out, id)
	}
	return out
}
