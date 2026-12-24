package engine

import (
	"fmt"
	"time"
)

// l613Dbg (HS2_L613_DBG=1، تنها آزمایشگاه): ردپای تکه‌ای که با بایت بی‌پاسخ هسته هرس شد.
var l613Dbg = envBoolDefault("HS2_L613_DBG", false)

func (m *mConn) l613TraceTrimLocked(x *msub, k int, now time.Time, sys bool, look func(*msub) (linkAck, bool)) {
	if !l613Dbg || m.tr == nil {
		return
	}
	la, ok := subLinkAck(x)
	if ok && la.unacked == 0 {
		return
	}
	var rd int64 = -1
	if mt := dcMeterOf(x); mt != nil {
		rd = (ctrlNow() - mt.lastRd.Load()) / 1e6
	}
	r := x.sent[k-1]
	m.tr.ev("l613 dbg: trim sub %d k %d off %d..%d age %v keep %v sys %v ok %v unacked %d rto %v rdAge %dms", x.idx, k, x.sent[0].c.off, r.c.off+uint64(r.c.n),
		now.Sub(r.t).Round(time.Millisecond), subKeepAgeOf(x), sys, ok, la.unacked, la.rtoLoss, rd)
}

// l613TraceOpenLocked: چرا اتصال ساکت زیراتصالی باز نکرد.
func (m *mConn) l613TraceOpenLocked(live []*msub, now time.Time, d time.Duration) {
	if !l613Dbg || m.tr == nil || len(live) == 0 {
		return
	}
	var last int64
	o := ""
	nowc := ctrlNow()
	for _, s := range live {
		last = max(last, s.lastRecv.Load())
		o += fmt.Sprintf(" s%d dead %v chs %v ca %v gated %v cs226 %v l478 %v pend %v", s.idx, s.dead, s.closeHS, s.closeAfter, s.gated, cs226Silent(s, nowc), l478Silent(s, nowc), cs228Pending(s, nowc))
	}
	if sil := now.Sub(monoTime(last)); sil > 1500*time.Millisecond {
		m.tr.ev("l613 open: sil %v ret %v opening %v/%v retry %v rx %v closing %v hs %v fin %v lite %v callLike %v%s", sil.Round(time.Millisecond), d, m.lightOpening, m.stOpening,
			now.Before(m.lightRetryAt), m.b449DarkRx == last, m.closing, m.handshaking, m.peerFin, m.lite, !m.callLikeAt.IsZero(), o)
	}
}

// l613TraceLook: یک نگاه l597 و سبب ادامه ندادنش (تنها HS2_L613_DBG).
func (m *mConn) l613TraceLook(why string, at, nowc int64) {
	if l613Dbg {
		m.mu.Lock()
		m.l613TraceLookLocked(why, at, nowc)
		m.mu.Unlock()
	}
}

func (m *mConn) l613TraceLookLocked(why string, at, nowc int64) {
	if !l613Dbg || len(m.subs) == 0 || !m.rawW.Load() {
		return
	}
	s := m.subs[0]
	var rd, wr, ps int64
	if mtr := dcMeterOf(s); mtr != nil {
		rd, wr, ps = mtr.marks()
	}
	var ack, rtt time.Duration
	un := -1
	if l, ok := s.key.(Link); ok {
		if ts, ok := linkTCPStatsOf(l); ok {
			ack, rtt, un = ts.lastAck, time.Duration(ts.rttUs)*time.Microsecond, int(ts.unacked)
		}
	}
	ms := func(x int64) int64 { return (nowc - x) / 1e6 }
	m.tr.ev("l613 look %s: at %dms fin %dms rd %dms wr %dms ps %dms ack %dms rtt %dms unacked %d silent %v wclosed %v subs %d mode %v", why,
		ms(at), ms(m.l608FinAt), ms(rd), ms(wr), ms(ps), ack.Milliseconds(), rtt.Milliseconds(), un, l596Silent(s, nowc), m.wclosed, len(m.subs), m.mode)
}
