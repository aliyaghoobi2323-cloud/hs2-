package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// l493e SLOWPRI (Kharej, HS2_L493_SLOWPRI, default off).
//
// Lab l493 k3H/664106 (THR=16kb/s, one link policed ~25 KB/s exit->Iran):
// a lite one-copy download's primary rode the policed link; its writer sat
// behind the full queue, but the primary dequeued a chunk every ~0.6 s, and
// each dequeue restarts b449's 1.5 s no-dequeue window (b449TickLocked), so
// the stuck rule never fired although a fresh Iran sub on another link had
// joined: the connection crawled ~45 s at ~25 KB/s until Iran reset it.
//
// Now, while b449 watches the primary (a one-copy Write waits on its full
// queue), the exit also measures the primary's dequeue rate over
// l493SlowFor windows. A window with at least one writer wait, a dequeue
// rate under l493SlowBps, kept chunks (the move's resend has the bytes), no
// client backpressure (l493Backpressure: the smux peer window used up while
// the link holds nothing unsent and is not in loss recovery means Iran's
// client reads slowly, not a slow link) and a target on another link
// (subResendTargetLocked, or l493JoinFreshTargetLocked under JOINFRESH)
// ends the primary through b449's own move. Otherwise the window restarts.
var (
	l493SlowPri = envBoolDefault("HS2_L493_SLOWPRI", false)
	l493SlowFor = time.Duration(envIntDef("HS2_L493_SLOWPRI_MS", 2000)) * time.Millisecond
	l493SlowBps = float64(envIntDef("HS2_L493_SLOWPRI_KBPS", 32)) * 1024
	// l493f: a primary under this rate moves to a sub that joined during
	// the stall (Iran's dark open: its receive went silent with every link
	// dark), lab m7S/331562 and m10S/922218: the primary crawled at ~125 KB/s
	// (over 32 KB/s), Iran's fresh sub joined, the conn crawled 19..39 s
	l493SlowJBps = float64(envIntDef("HS2_L493_SLOWPRI_JKBPS", 512)) * 1024

	l493SlowStat struct {
		moves, bp, noTgt, jmoves atomic.Uint64
	}
)

// l493SlowPriLocked (under m.mu, from b449TickLocked, b449 armed with p
// its live primary): the target to move to, or nil.
func (m *mConn) l493SlowPriLocked(p *msub, now time.Time) *msub {
	if p != m.l493SlowP {
		m.l493SlowP, m.l493SlowAt, m.l493SlowB0, m.l493SlowW0 = p, now, p.b449B, m.l493SlowW
		m.l493SlowT0 = monoNano(now)
		return nil
	}
	el := now.Sub(m.l493SlowAt)
	if el < l493SlowFor {
		return nil
	}
	got, waits := p.b449B-m.l493SlowB0, m.l493SlowW-m.l493SlowW0
	m.l493SlowAt, m.l493SlowB0, m.l493SlowW0 = now, p.b449B, m.l493SlowW
	if waits == 0 || float64(got) >= l493SlowJBps*el.Seconds() {
		return nil
	}
	var jt *msub // l493f: a sub that joined on another link since the watch began
	if float64(got) >= l493SlowBps*el.Seconds() {
		if jt = m.l493JoinedSinceLocked(p, m.l493SlowT0); jt == nil {
			return nil
		}
	}
	keep := m.stN > 0 || m.callKeepLocked() || (m.subKeepLocked() && p.subGapT.IsZero())
	if !keep {
		return nil
	}
	if l493Backpressure(p) {
		l493SlowStat.bp.Add(1)
		return nil
	}
	if jt != nil {
		l493SlowStat.jmoves.Add(1)
		m.tr.ev("l493f: primary sub %d crawls: %d B in %v (%d waits, %d queued): sub %d joined in the stall takes over", p.idx, got, el.Round(time.Millisecond), waits, p.queueLocked(), jt.idx)
		return jt
	}
	alt := m.subResendTargetLocked(p)
	if alt != nil && (alt.dcLeft || alt.dc.isDark || alt.dc.txDark || alt.bulk.Load() || alt.b449Kill) {
		alt = nil
	}
	if alt == nil {
		alt = m.l493JoinFreshTargetLocked(p, now)
	}
	if alt == nil {
		l493SlowStat.noTgt.Add(1)
		return nil
	}
	l493SlowStat.moves.Add(1)
	m.tr.ev("l493e: primary sub %d slow: %d B in %v (%d waits, %d queued): sub %d takes over", p.idx, got, el.Round(time.Millisecond), waits, p.queueLocked(), alt.idx)
	return alt
}

// l493JoinedSinceLocked (under m.mu): the newest usable sub on another link
// than p's that joined after t0 (monoNano), not dark nor in loss recovery.
func (m *mConn) l493JoinedSinceLocked(p *msub, t0 int64) *msub {
	dk := subLinkKey(p)
	var best *msub
	for _, x := range m.subs {
		if x == p || x.dead || x.retired || x.closeHS || x.closeAfter || x.gated || x.bulk.Load() || x.b449Kill ||
			x.dcLeft || x.dc.isDark || x.dc.txDark || x.l485Join <= t0 {
			continue
		}
		if dk != nil && subLinkKey(x) == dk {
			continue
		}
		if la, ok := subLinkAck(x); ok && la.rtoLoss {
			continue
		}
		if best == nil || x.l485Join > best.l485Join {
			best = x
		}
	}
	return best
}

func l493SlowLogPart() string {
	if !l493SlowPri {
		return ""
	}
	return fmt.Sprintf(" · slowpri %d bp %d notgt %d joined %d", l493SlowStat.moves.Load(), l493SlowStat.bp.Load(), l493SlowStat.noTgt.Load(), l493SlowStat.jmoves.Load())
}
