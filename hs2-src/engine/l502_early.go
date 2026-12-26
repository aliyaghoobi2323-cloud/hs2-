package engine

import (
	"log"
	"sync"
	"sync/atomic"
	"time"
)

// l502 early first rescue (HS2_L502_EARLY, rc15p6 default on, =0 off; Iran only, no wire
// change; needs HS2_L499_FIRSTRESCUE=1 for the hedge role).
//
// Lab l499b: a light probe opened 0.2-0.5 s after a blackhole began lands
// (first sub + hedge) on blackholed links. FIRSTRESCUE opens a sub with the
// hedge role, but only on b449's dark open, ~1.2 s after the start (the
// link's silence must reach darkcallAfter), so these probes took ~1.3 s.
// The signs are there much earlier: at open the link's rdAge was 226-512 ms
// with unacked 7-33, lost > 0 and the socket in loss recovery.
//
// With the key, a NEW lite connection that has received nothing yet looks at
// HS2_L502_EARLY_MS (default 350) after its newest sub opened: when every
// live sub's link (a) wrote after its last read and read nothing for
// HS2_L502_RD_MS (default 250) and (b) its TCP_INFO shows unacked data with a
// retransmit backoff or retransmitted segments, it opens one sub on another
// link at once, with the hedge role (first-or-join), as b449's dark open
// would later, on a link that read within 400 ms (LIVEPICK's mark). One early open per connection; the check repeats every
// l502Poll until l502Until. A healthy link fails (a) under traffic, and an
// idle link waiting for a slow origin fails (b) (its data is acked).
//
// Lab l502 z (first cut): the early sub is a third live sub, and b449's dark
// open skips a connection with three (non-fast): a probe whose early sub also
// landed on a dark link then got no later rescue (2 fails a B run). Now a
// connection whose early open went may still have that later dark open with
// three live subs.

var (
	l502On    atomic.Bool
	l502MinNs atomic.Int64
	l502RdNs  atomic.Int64
	l502Until = 1500 * time.Millisecond
	l502Poll  = 100 * time.Millisecond

	l502Stat struct {
		checks atomic.Uint64 // connections checked at the early window (first check)
		opens  atomic.Uint64 // early rescue opens
		rdOld  atomic.Uint64 // checks where every link was read-silent but TCP_INFO did not confirm
	}
)

func init() {
	l502On.Store(envBoolDefault("HS2_L502_EARLY", true)) // rc15p6 (l504): default on (=0 off)
	l502MinNs.Store(int64(time.Duration(envIntDef("HS2_L502_EARLY_MS", 350)) * time.Millisecond))
	l502RdNs.Store(int64(time.Duration(envIntDef("HS2_L502_RD_MS", 250)) * time.Millisecond))
}

// l502SickHook: tests replace the per-sub link check.
var l502SickHook atomic.Pointer[func(*msub, int64) (rdOld, sick bool)]

// l502Sick: s's link read nothing for HS2_L502_RD_MS while a write waits
// (rdOld), and its socket has unacked data in retransmit (sick).
func l502Sick(s *msub, nowc int64) (rdOld, sick bool) {
	if h := l502SickHook.Load(); h != nil {
		return (*h)(s, nowc)
	}
	mtr := dcMeterOf(s)
	if mtr == nil {
		return false, false
	}
	if l655Stuck(mtr) {
		l655Stat.early.Add(1)
		return true, true
	}
	rd, wr, _ := mtr.marks()
	if rd == 0 || wr <= rd || nowc-rd < l502RdNs.Load() {
		return false, false
	}
	_, _, _, _, unacked, backoff, retrans, ok := darkcallRead(s)
	return true, ok && unacked > 0 && (backoff > 0 || retrans > 0)
}

// l502EarlyLocked (Iran lite, under m.mu, from b449DarkOpenLocked): the
// early check; it may start the open itself. It returns when to look again
// (0: no need).
func (m *mConn) l502EarlyLocked(live []*msub, now time.Time) time.Duration {
	if !l502On.Load() || !l499FirstRescueOn.Load() || m.l502Done || !m.iran || !m.h3 || !m.lite ||
		m.mode != planeLight || m.ended || m.closing || m.handshaking || m.peerFin || len(live) == 0 || len(live) > 2 {
		return 0
	}
	r := &m.r
	r.mu.Lock()
	recvd := r.next
	r.mu.Unlock()
	if recvd != 0 {
		m.l502Done = true
		return 0
	}
	var last int64
	n := 0 // last: the newest sub's open (nothing received yet)
	for _, s := range live {
		if s.dead {
			continue
		}
		if s.closeHS || s.closeAfter || s.gated {
			return 0
		}
		n++
		last = max(last, s.lastRecv.Load())
	}
	if n == 0 || last == 0 {
		return 0
	}
	age := now.Sub(monoTime(last))
	minAge := time.Duration(l502MinNs.Load())
	if age < minAge {
		return minAge - age + time.Millisecond
	}
	if age > l502Until {
		m.l502Done = true
		return 0
	}
	if !m.l502Seen {
		m.l502Seen = true
		l502Stat.checks.Add(1)
		l502LogStart()
	}
	nowc := ctrlNow()
	allOld, allSick := true, true
	for _, s := range live {
		if s.dead {
			continue
		}
		old, sick := l502Sick(s, nowc)
		allOld, allSick = allOld && old, allSick && sick
		if !old {
			break // a link that reads is not dark: no TCP_INFO for the rest
		}
	}
	if !allSick {
		if allOld {
			l502Stat.rdOld.Add(1)
		}
		return l502Poll
	}
	if m.lightOpening || m.stOpening || now.Before(m.lightRetryAt) {
		return l502Poll
	}
	m.l502Done, m.l502Opened = true, true
	m.l501Done = true // l504: one rescue per conn (no l501 FIRSTBYTE open after this one)
	// b449DarkRx is left alone: b449's dark open at ~1.2 s still comes if
	// the conn stays silent (lab l502 w: with it set, an early sub that went
	// away blocked that rescue: 1-2 probe fails a B run, A ~0)
	m.lightOpening = true
	l502Stat.opens.Add(1)
	b449Stat.darkOpens.Add(1)
	m.tr.ev("l502: nothing received %v, every sub's link in retransmit: early open", age.Round(time.Millisecond))
	avoid := make([]any, 0, len(live)+len(m.deadKeys)+1)
	for _, s := range live {
		avoid = append(avoid, avoidKey(s.key))
	}
	avoid = append(avoid, m.deadAvoidLocked()...)
	avoid = m.l499FirstRescueLocked(avoid)
	// at ~350 ms the blackholed links are not yet waitskip's (1 s ping wait):
	// LIVEPICK's mark keeps the pick off every link silent for 400 ms
	avoid = l480WithLiveAlways(avoid)
	go m.openLight(avoid)
	return b449DarkFast
}

var l502LogOnce sync.Once

// l502b (HS2_L502_REPLAY with HS2_L502_EARLY, rc15p6 default on, =0 off): lab l502
// trace u1B: the early sub opened at 350-550 ms with sendOff=5, but the
// early buffer (hedge3Dur, 200 ms in rc15) was already released, so the
// request reached it only by l477's tail resend, which waits for ~700 ms of
// silence on the first sub's link: when the probe opened right at the
// blackhole start the resend never came, the exit made the conn from the
// early sub with nothing to send (sent=0) and the probe failed at 5 s. With
// the key the early buffer of a conn that has received nothing is held up to
// l502Until past its window, so addSubLocked replays bytes [0, sendOff) on
// the early sub at once.
var l502Replay atomic.Bool

func init() { l502Replay.Store(envBoolDefault("HS2_L502_REPLAY", true)) } // rc15p6 (l504): default on (=0 off)

// l502HoldLocked (under m.mu): keep the early buffer past its window.
func (m *mConn) l502HoldLocked(now time.Time) bool {
	if !l502Replay.Load() || !l502On.Load() || !m.iran || !m.h3 || m.early.until.IsZero() || now.Sub(m.early.until) > l502Until {
		return false
	}
	r := &m.r
	r.mu.Lock()
	recvd := r.next
	r.mu.Unlock()
	return recvd == 0
}

func l502LogStart() {
	l502LogOnce.Do(func() {
		go func() {
			var last [3]uint64
			for range time.Tick(30 * time.Second) {
				c := [3]uint64{l502Stat.checks.Load(), l502Stat.opens.Load(), l502Stat.rdOld.Load()}
				if c != last {
					last = c
					log.Printf("l502 early (HS2_L502_EARLY_MS=%d RD_MS=%d): checked=%d opens=%d rdold-unconfirmed=%d",
						time.Duration(l502MinNs.Load()).Milliseconds(), time.Duration(l502RdNs.Load()).Milliseconds(), c[0], c[1], c[2])
				}
			}
		}()
	})
}
