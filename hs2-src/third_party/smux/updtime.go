package smux

import (
	"sync/atomic"
	"time"
)

// hs2 l496 (HS2_L496_UPDTIME, default off): a time-based UPD in addition to
// the byte threshold. The sender learns that a stream's data was read only
// from UPDs, sent once per win/div consumed bytes (~64 KB, awConsumed); an
// 8 KB/s call stream thus went seconds without proof of delivery, and the
// engine's give-up resend re-sent tens of KB the peer already had. With
// SetUpdTime(d > 0) a read that consumed bytes not yet reported sends a UPD
// once d has passed since this stream's last one. No timer: only a read
// (a stream that is being consumed) checks, so an idle stream costs nothing
// and a busy heavy stream crosses the byte threshold long before d. A UPD
// is an existing frame; the peer takes any UPD whose consumed count did not
// go back (Stream.update), so an extra one only refreshes peerConsumed.
var updTimeNs atomic.Int64

// UpdTimeSent counts UPDs sent by the time rule only (overhead metric).
var UpdTimeSent atomic.Uint64

// SetUpdTime sets the time-based UPD interval (0: off).
func SetUpdTime(d time.Duration) { updTimeNs.Store(int64(d)) }

// l496b (HS2_L496_UPDCALL): with SetUpdCallOnly(true) the time rule applies
// only to streams marked by SetUpdCall (the engine's call-like connections);
// every other stream keeps the byte rule alone. The rule runs where the
// stream is READ: the mark matters on the receiving side of the data, whose
// UPDs tell the sender what was consumed.
var updCallOnly atomic.Bool

// SetUpdCallOnly: time rule for marked streams only (true) or all (false).
func SetUpdCallOnly(on bool) { updCallOnly.Store(on) }

// UpdCallOnly reports SetUpdCallOnly.
func UpdCallOnly() bool { return updCallOnly.Load() }

// SetUpdCall marks (or unmarks) this stream for the time rule
// (SetUpdCallOnly). Cheap: one atomic store; safe from any goroutine.
func (s *Stream) SetUpdCall(on bool) {
	if s.updCall.Load() != on {
		s.updCall.Store(on)
		if on {
			UpdCallMarked.Add(1)
		}
	}
}

// UpdCallMarked counts streams marked for the time rule (each off->on).
var UpdCallMarked atomic.Uint64

// UpdTime returns the interval set by SetUpdTime.
func UpdTime() time.Duration { return time.Duration(updTimeNs.Load()) }

// updTimeDue (bufferLock held): bytes consumed since the last UPD and the
// interval passed since it. now is set when due.
func (s *Stream) updTimeDue(now *int64) bool {
	t := updTimeNs.Load()
	if t <= 0 || s.incr == 0 || (updCallOnly.Load() && !s.updCall.Load()) {
		return false
	}
	*now = nowNano()
	return *now-s.updAt >= t
}

// updTimeMark (bufferLock held): a UPD was computed now (any rule).
func (s *Stream) updTimeMark(now int64, timeRule bool) {
	if updTimeNs.Load() <= 0 {
		return
	}
	if now == 0 {
		now = nowNano()
	}
	s.updAt = now
	if timeRule {
		UpdTimeSent.Add(1)
	}
}
