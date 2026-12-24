package smux

import (
	"sync/atomic"
	"time"
)

// hs2 l609 (HS2_L609_SLOWWIN): a download whose user reads slower than the link
// delivers keeps only what that user needs in the link's receive bucket.
//
// Every stream may leave its whole window (MaxStreamBuffer, 2 MiB in hs2)
// unread, and the session's bucket (8 MiB) is four of those: five slow or
// frozen users stop recvLoop, and with it every light stream of the link. The
// loan (lend_l607.go) only moves that point; at 3000 slow downloads it would
// take 6 GB.
//
// Once the streams of a session hold half its bucket, a stream with slowMin or
// more unread gets a window of what its user read in the last while
// (slowKeep's worth, at least slowMin), told to the peer at once in a plain
// UPD. While capped it sends a UPD every quarter window; when the user keeps
// up (at most a quarter unread) the window doubles until the usual one is
// back. A link whose users read is never touched. No wire change: a sender
// honours whatever window a UPD carries (autowin.go shrinks the same way).
// Only with AutoWindow (its UPDs are numbered, so an older one never wins).
const (
	slowMin     = 256 << 10
	slowKeep    = 500 * time.Millisecond
	slowRateMin = 50 * time.Millisecond // a shorter span says nothing about the rate
)

// SlowWin switches it on.
var SlowWin atomic.Bool

var slowCaps, slowLifts, slowNow atomic.Int64

// SlowCounts: windows capped, given back, and capped now.
func SlowCounts() (caps, lifts, now int64) {
	return slowCaps.Load(), slowLifts.Load(), slowNow.Load()
}

// slowState is guarded by the stream's bufferLock; win is also read by sendUPD.
type slowState struct {
	unread int           // bytes in s.buffers
	win    atomic.Uint32 // the capped window; 0: not capped
	at     int64         // rate mark: unix ns and numRead then
	read   uint32
	rate   uint32 // bytes/s over the last span
}

// slowMark (bufferLock held) moves the rate mark.
func (s *Stream) slowMark(now int64) {
	w := &s.slow
	if d := now - w.at; w.at == 0 || d >= int64(slowRateMin) {
		if w.at != 0 {
			w.rate = uint32(min(float64(s.numRead-w.read)*1e9/float64(d), 1<<31))
		}
		w.at, w.read = now, s.numRead
	}
}

// slowWant: the window a user reading at the marked rate needs.
func (w *slowState) want() uint32 {
	return max(uint32(uint64(w.rate)*uint64(slowKeep)/uint64(time.Second)), slowMin)
}

// slowFull (bufferLock held): the window without the cap.
func (s *Stream) slowFull() uint32 {
	if a := s.aw; !a.off {
		return a.win
	} else if a.offWin > 0 {
		return a.offWin
	}
	return uint32(s.sess.config.MaxStreamBuffer)
}

// slowPushed (recvLoop, bufferLock held): n bytes arrived.
func (s *Stream) slowPushed(n int) {
	w := &s.slow
	w.unread += n
	if w.unread < slowMin || w.win.Load() != 0 || s.numRead == 0 || s.aw.closed || !SlowWin.Load() {
		return
	}
	if int64(atomic.LoadInt32(&s.sess.bucket))-s.sess.lent.Load() >= int64(s.sess.config.MaxReceiveBuffer/2) {
		return
	}
	s.slowMark(nowNano())
	nw := w.want()
	if nw >= s.slowFull() {
		return
	}
	slowCaps.Add(1)
	slowNow.Add(1)
	w.win.Store(nw)
	s.aw.probeOn = false
	s.incr = 0
	go s.sendWindowUpdateSeq(s.numRead, nw, s.nextUPDSeqLocked())
}

// slowConsumed (bufferLock held): the UPD rule of a capped stream.
func (s *Stream) slowConsumed(force bool) (consumed, window, seq uint32) {
	w := &s.slow
	cur := w.win.Load()
	if s.incr < min(cur/4, s.slowFull()/max(s.aw.div, 2)) && !force {
		return 0, 0, 0
	}
	s.slowMark(nowNano())
	nw := min(w.want(), cur)
	if w.unread <= int(cur/4) {
		nw = cur * 2
	}
	if full := s.slowFull(); nw >= full {
		nw = full
		s.slowLift()
		if a := s.aw; !a.off {
			a.pendingUPD, a.limit, a.limitWin = false, s.numRead+nw, nw
		}
	} else {
		w.win.Store(nw)
	}
	s.incr = 0
	return s.numRead, nw, s.nextUPDSeqLocked()
}

// slowLift (bufferLock held): not capped any more (or the stream ended).
func (s *Stream) slowLift() {
	if s.slow.win.Swap(0) != 0 {
		slowLifts.Add(1)
		slowNow.Add(-1)
	}
}
