package repo

import (
	"sync"

	apipb "github.com/kopia/kopia/internal/grpcapi"
)

// sessionMutations tracks the requests of one session to the repository server
// that change the repository, to tell whether everything they changed has been
// flushed. Only then can a broken session be replaced by a new one: the server
// keeps what a session writes until the session flushes, so the changes of an
// unflushed session that broke may be lost, and a new session would not know.
//
// The server handles a session's requests concurrently, so a flush covers a
// change only if the change was answered before the flush was sent.
type sessionMutations struct {
	mu sync.Mutex

	// +checklocks:mu
	pending map[int64]struct{} // request IDs sent and not yet answered

	// +checklocks:mu
	sent int64 // changes sent

	// +checklocks:mu
	flushed int64 // value of sent covered by a successful flush
}

// isMutation tells whether the request changes the repository.
func isMutation(req *apipb.SessionRequest) bool {
	switch r := req.GetRequest().(type) {
	case *apipb.SessionRequest_WriteContent, *apipb.SessionRequest_PutManifest, *apipb.SessionRequest_DeleteManifest:
		return true
	case *apipb.SessionRequest_ApplyRetentionPolicy:
		return r.ApplyRetentionPolicy.GetReallyDelete()
	default:
		return false
	}
}

// markSent records a change about to be sent with the given request ID.
func (m *sessionMutations) markSent(rid int64) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.pending == nil {
		m.pending = map[int64]struct{}{}
	}

	m.pending[rid] = struct{}{}
	m.sent++
}

// markAnswered records that the server answered the given request, whatever
// it was.
func (m *sessionMutations) markAnswered(rid int64) {
	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.pending, rid)
}

// flushStarting is called before a flush is sent. When covers is true, a
// successful flush covers every change so far, and flushSucceeded(mark)
// records that.
func (m *sessionMutations) flushStarting() (mark int64, covers bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.sent, len(m.pending) == 0
}

// flushSucceeded records that the changes up to mark are flushed.
func (m *sessionMutations) flushSucceeded(mark int64) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.flushed = max(m.flushed, mark)
}

// allFlushed tells whether every change sent is known to be flushed, which is
// also the case when none was sent.
func (m *sessionMutations) allFlushed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.flushed == m.sent
}
