package smux

import (
	"io"
	"sync"
	"sync/atomic"
)

// hs2 l542 (HS2_L542_SESSWAKE, default off; SetSessWake): a stream's Read
// no longer selects on the session's shared error channels.
//
// Why (l539 lab1 storm, 4000 light conns, mutex profile of Iran): ~300 s of
// the ~330 s lock wait was runtime.unlock in selectgo / selparkcommit under
// Stream.waitRead. selectgo locks every channel of the select; the session's
// chSocketReadError and chProtoError are shared by all the streams of that
// session, so every read wake of every stream (a select that locks them
// twice: enqueue, then dequeue) serialised on the same two hchan locks, and
// every parked reader sat on their wait queues.
//
// How: each stream has its own chSessErr, closed (once) when the session's
// read or protocol error fires: notifyReadError / notifyProtoError set
// sessErrFired and then close chSessErr of every stream in the map under
// streamLock; a stream added to the map (OpenStream, cmdSYN) checks
// sessErrFired under streamLock right after the insert. The flag is set
// before notify takes streamLock, so a stream is either in the map when
// notify walks it or sees the flag when it is inserted. waitRead then
// selects only on per-stream channels; on chSessErr it returns the stored
// read error, else the protocol error (with both fired, the old select
// picked one at random too). Streams removed from the map before the error
// were closed (their die is closed) and return ErrClosedPipe as before.
// Off: the upstream select, unchanged. No wire change.
var sessWake atomic.Bool

// SetSessWake turns the per-stream session-error wake on or off. Set it
// before sessions are created (a stream made while off has no chSessErr
// and keeps the shared select).
func SetSessWake(on bool) { sessWake.Store(on) }

// SessWake reports SetSessWake.
func SessWake() bool { return sessWake.Load() }

type sessErrWake struct {
	ch   chan struct{}
	once sync.Once
}

func (w *sessErrWake) fire() { w.once.Do(func() { close(w.ch) }) }

// sessErrFanout wakes every stream's chSessErr (after the session's error
// value was stored and its shared channel closed).
func (s *Session) sessErrFanout() {
	s.sessErrFired.Store(true)
	s.streamLock.Lock()
	for _, st := range s.streams {
		if st.sessErr != nil {
			st.sessErr.fire()
		}
	}
	s.streamLock.Unlock()
}

// sessErrAddedLocked (streamLock held, st just put in the map).
func (s *Session) sessErrAddedLocked(st *Stream) {
	if st.sessErr != nil && s.sessErrFired.Load() {
		st.sessErr.fire()
	}
}

// sessErrValue: the error a stream woken by chSessErr returns.
func (s *Stream) sessErrValue() error {
	if e, ok := s.sess.socketReadError.Load().(error); ok && e != nil {
		return e
	}
	if e, ok := s.sess.protoError.Load().(error); ok && e != nil {
		return e
	}
	return io.ErrClosedPipe
}
