package engine

import (
	"fmt"
	"log"
	"sync/atomic"
	"time"
)

// l574 HS2_L574_CALLFREEZE (default off; no wire change; the opens and the
// join resend act on Iran, the switch resend on both sides).
//
// Lab3 l574 (three of four Iran IPs dead for 18 s, 200 calls, both ends
// traced; HS2_L567_DUPSET off and on alike): most calls that got no byte for
// 15 s and were then closed by their user froze in one of two ways.
//
//  1. Three subs, all dark, and nobody opens a fourth. A call that was once
//     rescued keeps the rescue's sub, so it enters the next outage with three.
//     b449's dark open skips a call with more than two live subs (only a
//     non-call conn, l478, or l502's early sub may be the third), and darkcall
//     has no candidate and no records ring to rescue from.
//
//  2. The dark open works (a fresh sub on a live link 1.1 s in), Kharej puts
//     its stranded chunks on it (rc15f), but Iran does not: rc15f runs only on
//     Kharej, l476/l477 leave calls out, and darkcall's switch 3 s later
//     resends from the records ring, which a conn that did not start raw
//     (rscCap false) does not have ("covered=false", resent 0). The kept
//     chunks sit in the dark subs' sent lists; Kharej holds every later byte
//     behind that hole until the outage ends.
//
//  3. (l575) The dark check wants a write after the link's last read. A link
//     whose socket buffer filled before the cut writes nothing more, and its
//     last queued bytes still trickle in, so one such sub kept "every link
//     dark" false for the whole outage (69 of 96 freezes left, lab3 D51/D52).
//     A sub darkcall's TCP_INFO poll calls dark counts as dark here too.
//
// With the key on: a call may dark-open with up to l574MaxLive live subs, at
// most l574MaxOpens times per silence, l574Gap apart (a fresh sub may land on
// a link that is dying too); a sub joining on Iran takes the chunks stranded
// on the call's silent subs; and a darkcall switch the ring did not cover
// resends the dark subs' kept chunks on the new primary. The receiver drops
// what it has by offset.
var l574On atomic.Bool

// l574Parts (HS2_L574_PARTS, lab only; default all): which halves of the key
// run. 1: the extra opens, 2: the resend at a join, 4: the resend at a switch, 8: the close of extra subs.
var l574Parts atomic.Int64

func init() {
	l574On.Store(envBoolDefault("HS2_L574_CALLFREEZE", false))
	l574Parts.Store(int64(envIntDefault("HS2_L574_PARTS", 15)))
}

func l574Part(b int64) bool { return l574Parts.Load()&b != 0 }

const (
	l574MaxLive   = 5
	l574MaxOpens  = 3
	l574Gap       = time.Second
	l574CallTTL   = time.Minute
	l574TrimAfter = 5 * time.Second
	l574YoungMin  = 500 * time.Millisecond
	l574YoungMax  = 20 * time.Second
)

var l574Stat struct {
	trims  atomic.Uint64 // extra subs closed after a rescue
	second atomic.Uint64 // second opens while one was pending
	opens  atomic.Uint64 // dark opens b449 alone would have refused
	joins  atomic.Uint64 // joins on Iran that took stranded chunks
	sw     atomic.Uint64 // uncovered switches that resent kept chunks
	chunks atomic.Uint64
	logAt  atomic.Int64
}

func l574LogPart() string {
	return fmt.Sprintf("l574 callfreeze %v opens %d second %d trims %d joins %d switches %d chunks %d", l574On.Load(),
		l574Stat.opens.Load(), l574Stat.second.Load(), l574Stat.trims.Load(), l574Stat.joins.Load(), l574Stat.sw.Load(), l574Stat.chunks.Load())
}

func l574Log() {
	now := monoNano(time.Now())
	last := l574Stat.logAt.Load()
	if last != 0 && now-last < int64(10*time.Second) || !l574Stat.logAt.CompareAndSwap(last, now) {
		return
	}
	log.Printf("mconn %s", l574LogPart())
}

// l574CallLocked: the key is on and m is a kept lite call, or was one within
// l574CallTTL: a freeze lasts longer than callFreeTTL (5 s), and a call still
// recovering from the last outage shows no call-like window for as long
// (lab3 XA 2026-12-23: 15 of 26 traced freezes left had callLikeAt 5-7 s old).
func (m *mConn) l574CallLocked(now time.Time) bool {
	return l574On.Load() && m.callKeepLocked() && now.Sub(m.callLikeAt) < l574CallTTL
}

// l574YoungLocked: m is not known as a call yet (two windows in a row make
// one), but since it opened it carried call-like bytes both ways. Lab3 D52
// 2026-12-23: 16 of 54 frozen calls were 1-4 s old at the cut; their dark open
// then waited in the pick queue behind thousands of others for 15 s.
func (m *mConn) l574YoungLocked(live []*msub, now time.Time) bool {
	if !l574On.Load() || !m.lite || m.stN != 0 || !m.callLikeAt.IsZero() || m.zsBorn.IsZero() || now.Sub(m.zsBorn) > l574YoungMax {
		return false
	}
	last := int64(0)
	for _, s := range live {
		last = max(last, s.lastRecv.Load())
	}
	sec := monoTime(last).Sub(m.zsBorn).Seconds()
	if last == 0 || sec < l574YoungMin.Seconds() {
		return false
	}
	m.r.mu.Lock()
	got := m.r.next
	m.r.mu.Unlock()
	return float64(min(got, m.sendOff))/sec >= mCallMinRate && float64(max(got, m.sendOff))/sec <= mCallMaxRate
}

// l574SecondOpenLocked (every live sub's link dark, an open already pending):
// the pending open may wait in the pick queue, started before m counted as a
// call, or sit on a link that died too. After l574Gap a second one goes,
// latency-class (openLight2, one at a time, l574MaxOpens per silence).
func (m *mConn) l574SecondOpenLocked(live []*msub, now time.Time) {
	if !m.lightOpening || m.stOpening {
		m.l574PendAt = time.Time{}
		return
	}
	if m.l574PendAt.IsZero() || now.Sub(m.l574PendAt) > b449DarkRecent {
		m.l574PendAt = now
		return
	}
	if m.lightOpen2 || m.open == nil || !m.l574AgainLocked(now) || now.Sub(m.l574PendAt) < l574Gap {
		return
	}
	m.lightOpen2 = true
	m.l574N++
	m.l574At = now
	m.b458Stamp(now)
	l574Stat.second.Add(1)
	m.tr.ev("l574: every link dark and an open pending: open a second")
	avoid := make([]any, 0, len(live)+len(m.deadKeys))
	for _, s := range live {
		avoid = append(avoid, avoidKey(s.key))
	}
	avoid = append(avoid, m.deadAvoidLocked()...)
	go m.openLight2(l498Avoid(avoid))
}

// l574TrimLocked (the Iran lite tick, s not idle): a call's rescues leave it
// with three to five subs, and a call never pauses, so none goes idle: lab3
// N64 2026-12-23 went from 2.0 to 3.5 subs a call over five cuts (off: 2.4),
// each cut then left more buffers to resend and flush. True: close s by the
// handshake. l574TrimAfter after the last rescue open, when p and another sub
// were heard within a second and neither is dark; one a second, the worst
// first (dark, then on a cut link, then lowered, then the oldest).
func (m *mConn) l574TrimLocked(live []*msub, s, p *msub, now time.Time) bool {
	if !l574Part(8) || len(live) <= 2 || p == nil || s == p || !m.l574CallLocked(now) || m.handshaking || m.lightOpening || m.lightOpen2 ||
		m.l574At.IsZero() || now.Sub(m.l574At) < l574TrimAfter || now.Sub(m.l574TrimAt) < l574Gap ||
		!mconnCloseHS.Load() || !subCloseHS(s.rw) {
		return false
	}
	good := func(x *msub) bool {
		return !b262DarkLocked(x) && !b449DarkSilent(x) && now.Sub(monoTime(x.lastRecv.Load())) < l574Gap
	}
	n, ok, worst, rank := 0, 0, (*msub)(nil), 0
	for _, x := range live {
		if x.dead || x.closeHS || x.closeAfter || x.gated || x.stripe || x.bulk.Load() {
			continue
		}
		n++
		if x != s && good(x) {
			ok++
		}
		if x == p {
			continue
		}
		r := 3
		switch {
		case b262DarkLocked(x):
			r = 0
		case rescueCutKey(x.key):
			r = 1
		case rescueLowKey(x.key):
			r = 2
		}
		if worst == nil || r < rank {
			worst, rank = x, r
		}
	}
	if n <= 2 || s != worst || ok < 2 || !good(p) {
		return false
	}
	m.l574TrimAt = now
	l574Stat.trims.Add(1)
	m.tr.ev("l574: extra sub %d closed (%d live, %d good)", s.idx, n, ok)
	return true
}

// l574AgainLocked (b449DarkOpenLocked, every live sub's link dark, one open
// already made in this silence): another one may go.
func (m *mConn) l574AgainLocked(now time.Time) bool {
	return m.l574N < l574MaxOpens && now.Sub(m.l574At) >= l574Gap
}

// l574StrandedLocked (under m.mu): the chunks to lacks and the call's silent
// or dark subs still keep go on to. Returns the chunks queued.
func (m *mConn) l574StrandedLocked(to *msub, now time.Time) int {
	n := 0
	for _, s := range m.subs {
		if s == to || s.dead || s.retired || s.bulk.Load() {
			continue
		}
		if !s.dc.isDark && !s.dc.txDark && !s.dcLeft && // dcLeft: left as dark, no answer since
			(now.Sub(monoTime(s.lastRecv.Load())) < rc15fSilent || !b449DarkSilent(s)) {
			continue
		}
		n += m.b270ResendLocked(s, to, s.b270End > 0, now)
	}
	l574Stat.chunks.Add(uint64(n))
	return n
}

// l574JoinResLocked (addSubLocked, under m.mu, nw just added).
func (m *mConn) l574JoinResLocked(nw *msub, now time.Time) {
	if !l574Part(2) || !m.iran || nw.bulk.Load() || m.mode != planeLight || m.ended || !m.l574CallLocked(now) {
		return
	}
	if n := m.l574StrandedLocked(nw, now); n > 0 {
		l574Stat.joins.Add(1)
		m.tr.ev("l574: %d stranded chunks on joining sub %d", n, nw.idx)
		l574Log()
	}
}

// l574SwitchResLocked (dcSwitchLocked, to is the primary now and the records
// ring did not cover what the dark primary may have lost).
func (m *mConn) l574SwitchResLocked(to *msub, now time.Time) {
	if !l574Part(4) || !m.l574CallLocked(now) {
		return
	}
	if n := m.l574StrandedLocked(to, now); n > 0 {
		l574Stat.sw.Add(1)
		m.tr.ev("l574: uncovered switch, %d stranded chunks on sub %d", n, to.idx)
		l574Log()
	}
}
