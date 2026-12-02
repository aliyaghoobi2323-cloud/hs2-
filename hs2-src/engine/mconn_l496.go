package engine

import (
	"fmt"
	"time"

	"github.com/xtaci/smux"
)

// l496 (HS2_L496_UPDTIME, ms, default 0 = off): smux sends a UPD also when a
// stream consumed bytes and this many ms passed since its last UPD
// (third_party/smux/updtime.go). The sender's per-sub ack (peerConsumed)
// then trails a call by ~this interval instead of ~64 KB, so HS2_L495_ACKSKIP
// leaves out of the cs223 give-up resend what the peer already read.
// l496 lab3: the call gain was large, but on every stream (crowd 300 x ~4
// UPD/s) it cost ~+12% CPU.
//
// l496b (HS2_L496_UPDCALL, ms, default 250 since rc15p5, 0 = off; wins over UPDTIME): the same
// time rule only on the subs of a connection this side classifies as a call
// (callLikeAt within b274RecentTTL, set by callRollLocked from both
// directions' bytes of a send window). The UPD is sent by the side that
// READS the stream, so each side's mark speeds up the proof its peer's
// sender gets; a call is two-way and both sides roll their own send
// windows, so both mark their subs. Marks clear when the call goes quiet.
var l496Call bool

const l496UpdCallDefault = 250 // rc15p5

func init() {
	// rc15p5: UPDCALL=250 by default (=0 off; UPDTIME stays off: +12% CPU)
	if ms := envIntDefZero("HS2_L496_UPDCALL", l496UpdCallDefault); ms > 0 && ms <= 10000 { // p5abl: =0 off (was envIntDefault: 0 kept 250)
		smux.SetUpdTime(time.Duration(ms) * time.Millisecond)
		smux.SetUpdCallOnly(true)
		l496Call = true
	} else if ms := envIntDefault("HS2_L496_UPDTIME", 0); ms > 0 && ms <= 10000 {
		smux.SetUpdTime(time.Duration(ms) * time.Millisecond)
	}
}

// setUpdCallOf marks a sub's smux stream (through mconnSub, exitCountedStream).
func setUpdCallOf(v any, on bool) {
	switch a := v.(type) {
	case interface{ setUpdCall(bool) }:
		a.setUpdCall(on)
	case interface{ SetUpdCall(bool) }:
		a.SetUpdCall(on)
	}
}

func (s *mconnSub) setUpdCall(on bool) { setUpdCallOf(s.stream, on) }

// l496MarkLocked (callRollLocked, m.mu held): mark the subs while the
// connection is call-like, unmark once it is not. Only call-like or
// previously marked connections walk their subs.
func (m *mConn) l496MarkLocked(now time.Time) {
	if !l496Call {
		return
	}
	on := !m.callLikeAt.IsZero() && now.Sub(m.callLikeAt) < b274RecentTTL
	if !on && !m.l496Mk {
		return
	}
	m.l496Mk = on
	for _, s := range m.subs {
		if s.rw != nil {
			setUpdCallOf(s.rw, on && !s.dead && !s.retired)
		}
	}
}

func l496LogPart() string {
	return fmt.Sprintf(" · l496 updtime %d upd %d call %v marked %d", smux.UpdTime().Milliseconds(), smux.UpdTimeSent.Load(),
		smux.UpdCallOnly(), smux.UpdCallMarked.Load())
}
