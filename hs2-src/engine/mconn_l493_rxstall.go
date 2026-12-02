package engine

import (
	"encoding/binary"
	"fmt"
	"slices"
	"sync/atomic"
	"time"
)

// l493 RXSTALL (Iran, lite, HS2_L493_RXSTALL, default off).
//
// Prod (Kharej t1 evening 2026-12-01, rel69r-rc15p3): "b449 lite stuck ...
// no other sub" 15 recoveries in 4.5 h, 4 over 2 s, max 21.5 s. The exit's
// one-copy primary stops writing while it is the conn's only sub; the exit
// cannot open a sub and b449 waits for Iran's next one. Iran's b449 dark
// open (b449DarkOpenLocked) covers only a link that is silent while
// pending (cs226Silent): a primary that is slow or stuck on a link that
// still reads (other conns' records, a policed or bloated path) is not
// dark, so nothing opens until a stripe/upgrade open happens to come
// (~11 s, lab l492 THR: 8-14 such recoveries a minute, max ~9 s).
//
// Now: Iran's lite conn (at most 3 usable subs, none fresh on another
// link: the exit's b449 measure) whose sub that received last got a full chunk (the exit had more queued: a response's end is a short
// record) and whose receive then went silent for HS2_L493_RXSTALL_MS
// (default 1000) opens one light sub on another link, once per silence.
// The exit's b449 rule moves the stuck primary onto it (a fresh sub on
// another link: subResendTargetLocked). No wire change. Cost: one extra
// sub per silence after a full record (a download paused mid-stream, e.g.
// its client stopped reading), closed again as idle after mLiteIdle.
var (
	l493On    atomic.Bool
	l493After = time.Duration(envIntDef("HS2_L493_RXSTALL_MS", 1000)) * time.Millisecond

	// l493b (exit, HS2_L493_HARD_MS, 0 = off): a one-copy primary without
	// kept chunks stuck this long moves at once to a fresh sub on another
	// link instead of waiting b449HardFor (8 s)
	l493Hard = time.Duration(envIntDef("HS2_L493_HARD_MS", 0)) * time.Millisecond
	// l493b (Iran, HS2_L493_XS): after an l493 open, an XS record on the
	// fresh sub once it is up: 1 = seq 0 (stale at the exit: ignored, only
	// makes the sub fresh there, subFreshLocked), 2 = a real seq (the exit
	// makes that sub its primary: darkcall switch with resend). Existing
	// record (xs261), sent only to a peer that announced it.
	l493Xs   = envIntDef("HS2_L493_XS", 0)
	l493XsTo = 5 * time.Second

	l493Stat struct {
		opens   atomic.Uint64 // subs opened for a silent single-sub receive
		held    atomic.Uint64 // ... due while an open or retry wait was on
		xs      atomic.Uint64 // XS records sent on the fresh sub
		xsExp   atomic.Uint64 // ... no fresh sub came within l493XsTo
		hard    atomic.Uint64 // exit: early moves by HS2_L493_HARD_MS
		joinTgt atomic.Uint64 // exit: l493c targets (a sub joined after the stall)
	}
)

func init() { l493On.Store(envBoolDefault("HS2_L493_RXSTALL", false)) }

// l493NoteRx (readLoop, a DATA record of n bytes): whether it was full.
func (s *msub) l493NoteRx(n int) {
	if l493On.Load() {
		s.l493Full.Store(n == mChunkMax)
	}
}

// l493RxStallLocked (Iran lite, under m.mu, from tick): live are the
// connection's live subs. It returns when to look again (0: no need).
func (m *mConn) l493RxStallLocked(live []*msub, now time.Time) time.Duration {
	if !l493On.Load() || !m.iran || !m.lite || m.mode != planeLight || m.ended || m.closing ||
		m.handshaking || m.peerFin {
		return 0
	}
	// the sub that received last (one copy: the exit's primary) and the
	// exit's b449 measure of an alternative (subResendTargetLocked: a fresh
	// usable sub on another link). Lab e/f1: Iran's bulk sub counted as
	// live and the exit's "no other sub" includes a second sub on the same
	// link or a stale one, so "exactly one live sub" fired 1-2 times a run
	// for 2-11 exit cases.
	var s *msub
	usable := 0
	for _, x := range live {
		if x.dead || x.closeHS || x.closeAfter || x.gated || x.bulk.Load() {
			continue
		}
		usable++
		if s == nil || x.lastRecv.Load() > s.lastRecv.Load() {
			s = x
		}
	}
	if s == nil || usable > 3 || !s.l493Full.Load() {
		return 0
	}
	last := s.lastRecv.Load()
	if last == 0 || last == m.l493Rx {
		return 0
	}
	sil := now.Sub(monoTime(last))
	if sil < l493After {
		return l493After - sil
	}
	if sil > b449DarkRecent {
		return 0
	}
	if m.lightOpening || m.stOpening || now.Before(m.lightRetryAt) {
		if m.l493Held != last {
			m.l493Held = last
			l493Stat.held.Add(1)
		}
		return b449DarkFast
	}
	sk := subLinkKey(s)
	for _, x := range live {
		if x == s || x.dead || x.closeHS || x.closeAfter || x.gated || x.bulk.Load() {
			continue
		}
		if (sk == nil || subLinkKey(x) != sk) && subFreshLocked(x, now) {
			return 0 // the exit has a target: its b449 moves there
		}
	}
	m.l493Rx = last
	if l493Xs > 0 {
		m.l493XsFrom, m.l493XsAt = s, now
		m.l493XsOld = append(m.l493XsOld[:0], m.subs...)
	}
	m.lightOpening = true
	l493Stat.opens.Add(1)
	m.tr.ev("l493: one sub, receive silent %v after a full record: open one", sil.Round(time.Millisecond))
	avoid := make([]any, 0, 1+len(m.deadKeys))
	avoid = append(avoid, avoidKey(s.key))
	avoid = append(avoid, m.deadAvoidLocked()...)
	go m.openLight(avoid)
	return 0
}

// l493XsLocked (Iran, under m.mu, from tick): the XS record on the fresh
// sub of the last l493 open. It returns when to look again (0: no need).
func (m *mConn) l493XsLocked(live []*msub, now time.Time) time.Duration {
	from := m.l493XsFrom
	if from == nil {
		return 0
	}
	if m.ended || m.closing || now.Sub(m.l493XsAt) > l493XsTo {
		m.l493XsFrom, m.l493XsOld = nil, nil
		l493Stat.xsExp.Add(1)
		return 0
	}
	fk := subLinkKey(from)
	for _, x := range live {
		if x == from || x.dead || x.retired || x.closeHS || x.closeAfter || x.gated || x.bulk.Load() || slices.Contains(m.l493XsOld, x) {
			continue
		}
		if fk != nil && subLinkKey(x) == fk || !xsPeer(x) {
			continue
		}
		m.l493XsFrom, m.l493XsOld = nil, nil
		if l493Xs >= 2 {
			if !m.xsSendLocked(x, now, true) {
				return 0
			}
		} else {
			c := getChunk(mRecXS)
			binary.BigEndian.PutUint64(c.buf[1:9], 0) // seq 0: stale at the exit
			x.push(c)
		}
		l493Stat.xs.Add(1)
		m.tr.ev("l493: XS (mode %d) on fresh sub %d", l493Xs, x.idx)
		return 0
	}
	return b449DarkFast
}

func l493LogPart() string {
	if !l493On.Load() && l493Hard == 0 && !l493JoinTgt {
		return ""
	}
	return fmt.Sprintf(" · l493 rxstall opens %d held %d xs %d xsExp %d hard %d jointgt %d", l493Stat.opens.Load(), l493Stat.held.Load(),
		l493Stat.xs.Load(), l493Stat.xsExp.Load(), l493Stat.hard.Load(), l493Stat.joinTgt.Load())
}

// l493c (exit, HS2_L493_JOINTGT, default off). Lab trace (s1X, keys off):
// the exit's one-copy primary stalls, Iran's dark open adds sub 2 at +1.2 s,
// the exit sees it join at +4.4 s, and moves only at +22 s: a sub is fresh
// (subFreshLocked) for subResendFresh (1 s) after its join, nothing arrives
// on it in a download, and the stuck rule restarts its 1.5 s window at
// every dequeue of a slow (not dead) primary, so a sub that joined
// mid-window is stale by the time the rule is ripe. Now a usable sub that
// joined after the primary's last dequeue (Iran opened it for this stall,
// or its stream is new) on another link counts as the target too.
var l493JoinTgt = envBoolDefault("HS2_L493_JOINTGT", false)

func (m *mConn) l493JoinTargetLocked(p *msub) *msub {
	if !l493JoinTgt || m.b449At.IsZero() {
		return nil
	}
	at := monoNano(m.b449At)
	dk := subLinkKey(p)
	var best *msub
	for _, x := range m.subs {
		if x == p || x.dead || x.retired || x.closeHS || x.closeAfter || x.gated || x.bulk.Load() || x.b449Kill || x.l485Join < at {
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
	if best != nil {
		l493Stat.joinTgt.Add(1)
		m.tr.ev("l493c: sub %d joined after the stall: the target", best.idx)
	}
	return best
}

// l493d (exit, HS2_L493_JOINFRESH, default off). Lab trace h2G/978175 and
// s1X/242146: JOINTGT (joined after the primary's last dequeue) fired once
// in 6 G runs: a slow (not dead) primary dequeues now and then, so b449At
// moves past the join of Iran's fresh sub, and that sub, which reads
// nothing in a download, is fresh (subFreshLocked) only 1 s after its join.
// Now a usable sub on another link that joined at most l493JoinFreshFor ago
// is a target even if it has read nothing since: no RTO loss on its link,
// not dark (isDark/txDark) and not left by a darkcall switch (dcLeft). It
// is not a bulk sub (a light conn never rides behind heavy bytes).
var (
	l493JoinFresh    = envBoolDefault("HS2_L493_JOINFRESH", false)
	l493JoinFreshFor = time.Duration(envIntDef("HS2_L493_JOINFRESH_MS", 10000)) * time.Millisecond
	l493JoinFreshN   atomic.Uint64
)

func (m *mConn) l493JoinFreshTargetLocked(p *msub, now time.Time) *msub {
	if !l493JoinFresh {
		return nil
	}
	nm := monoNano(now)
	dk := subLinkKey(p)
	var best *msub
	for _, x := range m.subs {
		if x == p || x.dead || x.retired || x.closeHS || x.closeAfter || x.gated || x.bulk.Load() || x.b449Kill ||
			x.dcLeft || x.dc.isDark || x.dc.txDark {
			continue
		}
		if x.l485Join == 0 || nm-x.l485Join > int64(l493JoinFreshFor) {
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
	if best != nil {
		l493JoinFreshN.Add(1)
		m.tr.ev("l493d: sub %d joined %v ago: the target", best.idx, time.Duration(nm-best.l485Join).Round(time.Millisecond))
	}
	return best
}

// l493d (log only, always on): the exit's "no other sub" cases split into
// backpressure (the primary's stream has its peer window used up while its
// link holds nothing unsent and is not in loss recovery: the bytes reached
// Iran, whose receive buffer is full because its client reads slowly, so
// Iran's readLoop holds the sub) and network stuck (the rest). Production's
// "no-other-sub recovered" mixed both (lab l493c: about half were paced or
// slow-client heavy downloads).
var l493NtStat struct {
	bp, net                  atomic.Uint64 // no-target cases by class
	netN, netMax, net2, net5 atomic.Uint64 // network cases that recovered
}

// l493Backpressure (under m.mu): whether p's stall is the peer's
// backpressure (see above).
func l493Backpressure(p *msub) bool {
	w, c, ok := ackMarksOf(p.rw)
	pw, ok2 := p.rw.(interface{ PeerWindow() uint32 })
	if !ok || !ok2 {
		return false
	}
	win := int64(pw.PeerWindow())
	if win == 0 || int64(int32(w-c)) < win-64<<10 {
		return false // the stream may send: its link is what holds it
	}
	tc := subTCP(p)
	if tc == nil {
		return false
	}
	busy, ok := tcpBusy(tc)
	if !ok || busy >= 64<<10 {
		return false
	}
	if la, ok := subLinkAck(p); ok && (la.rtoLoss || la.unacked > 48) {
		return false
	}
	return true
}

func l493NtLogPart() string {
	s := fmt.Sprintf(" · no-target bp %d net %d net-recovered %d max %d ms >2s %d >5s %d",
		l493NtStat.bp.Load(), l493NtStat.net.Load(), l493NtStat.netN.Load(), l493NtStat.netMax.Load(), l493NtStat.net2.Load(), l493NtStat.net5.Load())
	if l493JoinFresh {
		s += fmt.Sprintf(" · joinfresh %d", l493JoinFreshN.Load())
	}
	if l493DupHold {
		s += fmt.Sprintf(" · duphold %d", l493DupHeldN.Load())
	}
	return s
}

// l493d (Iran, HS2_L493_XS_DARK, default off; needs HS2_L493_XS >= 1): the
// XS record also on the fresh sub of a b449 dark open (lab s1X: the open
// that ended pattern B was a dark open, not an l493 one).
var l493XsDark = envBoolDefault("HS2_L493_XS_DARK", false)

// l493d (HS2_L493_DUPHOLD, default off). Lab j (THR, trace): every long
// pattern-B stall (17-30 s, both arms) ran: the one-copy primary stalls,
// b449 arms ("no target"), then "dup false -> true": noteWriteLocked closes
// the dup window at the next Write, the stall stretched it past
// 2*mHeavyWindow, so the conn counts as quiet and duplicates again; b449
// needs dupOff and disarms. Iran's fresh subs then get no byte (the writer
// waits behind the stuck primary's full queue), close as idle after ~6 s,
// and the conn ends reset ("a sub died holding the only copy"). Now a
// window that ends while b449 is armed (a one-copy Write waited on the
// full primary) keeps dup off: the quiet reading is the stall itself.
var (
	l493DupHold  = envBoolDefault("HS2_L493_DUPHOLD", false)
	l493DupHeldN atomic.Uint64
)

// l493DupHoldLocked (under m.mu, noteWriteLocked): whether a dup window
// that would turn duplication back on is the stall's and is held off.
func (m *mConn) l493DupHoldLocked() bool {
	if !l493DupHold || !m.b449Arm || !b449On.Load() {
		return false
	}
	if p := m.primary.Load(); p == nil || p.dead || p.queueLocked() == 0 {
		return false
	}
	l493DupHeldN.Add(1)
	m.tr.ev("l493d: dup window ended during a b449 stall: dup stays off")
	return true
}
