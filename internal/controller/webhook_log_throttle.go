package controller

import (
	"sync"
	"time"
)

// webhookLogInterval is the minimum gap between two log lines for the same
// receiver and failure reason.
const webhookLogInterval = time.Minute

// webhookLogMax bounds the number of (receiver, reason) pairs tracked. The
// reason strings are fixed texts and receivers are existing resources, so the
// bound is only a guard; when it is reached the map is reset and the next
// failure of every pair is logged again.
const webhookLogMax = 1024

// webhookLogThrottle lets one webhook verification failure through per
// receiver and reason per interval. The failures in between are counted and
// the count is reported with the next line that passes, so a flood of
// unauthenticated requests cannot grow the log at request rate and stays
// visible as a count.
type webhookLogThrottle struct {
	mu      sync.Mutex
	entries map[string]*webhookLogEntry
}

type webhookLogEntry struct {
	last       time.Time
	suppressed int64
}

// allow reports whether the failure of receiver for reason at now should be
// logged. When it returns true, suppressed is the number of failures with the
// same receiver and reason dropped since the previous line.
func (t *webhookLogThrottle) allow(receiver, reason string, now time.Time) (ok bool, suppressed int64) {
	key := receiver + "\x00" + reason
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.entries == nil {
		t.entries = map[string]*webhookLogEntry{}
	}
	e, found := t.entries[key]
	if !found {
		if len(t.entries) >= webhookLogMax {
			t.entries = map[string]*webhookLogEntry{}
		}
		t.entries[key] = &webhookLogEntry{last: now}
		return true, 0
	}
	if now.Sub(e.last) < webhookLogInterval {
		e.suppressed++
		return false, 0
	}
	suppressed = e.suppressed
	e.last, e.suppressed = now, 0
	return true, suppressed
}
