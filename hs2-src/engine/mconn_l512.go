package engine

import (
	"fmt"
	"log"
	"sync/atomic"
	"time"
)

// HS2_L512_SAMEPATH (both ends, default on since rc15p8): darkcall's switch (and b342's
// fast switch and xs261's rx-silent ask) skip every candidate sub on the
// same path (local IP > remote IP) as the dark primary: "likely as dark".
// That holds for an IP-wide outage, but a per-link failure leaves the other
// links of the path alive. Lab1 l510b g6B (FAULT=half: half of all links
// blackholed by port): call conn 19f69aa4faf5e7be had a live sub 2 on the
// primary's IP pair (another port); it was skipped, nothing else was a
// candidate, and neither end moved for the whole 9 s blackhole (call 9.1 s).
//
// With the key on, a same-path sub is still a candidate when its link is
// demonstrably live: a read within HS2_L512_FRESH_MS (default 300, 50..2000)
// and no write left unanswered for as long (nothing in flight, or ack
// progress within the window). cs194's ranking still prefers a sub on
// another path, so the same-path one wins only when it is the only live one.
var l512Same atomic.Bool

var l512Fresh = 300 * time.Millisecond

func init() {
	l512Same.Store(envBoolDefault("HS2_L512_SAMEPATH", true))
	if v := envIntDefault("HS2_L512_FRESH_MS", 300); v >= 50 && v <= 2000 {
		l512Fresh = time.Duration(v) * time.Millisecond
	}
}

var l512Stat struct {
	ok   atomic.Uint64 // same-path candidates admitted (live proof)
	skip atomic.Uint64 // same-path candidates still skipped (no fresh proof)
}

func l512LogPart() string {
	if !l512Same.Load() {
		return ""
	}
	return fmt.Sprintf(" · l512 samepath ok %d skip %d", l512Stat.ok.Load(), l512Stat.skip.Load())
}

// l512LiveSamePath (under m.mu, after s's dcLookLocked): true when the key is
// on and s's link is demonstrably live, so a same-path s may stay a candidate.
func l512LiveSamePath(s *msub, now time.Time, nowc int64) bool {
	if !l512Same.Load() {
		return false
	}
	return l512Live(&s.dc, now, nowc, l512Fresh)
}

func l512Live(d *dcSub, now time.Time, nowc int64, fresh time.Duration) bool {
	if !d.ok || d.isDark || d.txDark || d.lastRd == 0 || time.Duration(nowc-d.lastRd) >= fresh {
		l512Stat.skip.Add(1)
		return false
	}
	if d.unacked > 0 && now.Sub(d.ackAt) >= fresh {
		l512Stat.skip.Add(1)
		return false
	}
	l512Stat.ok.Add(1)
	return true
}

// HS2_L512_ALLDARK (Iran, default off): a call whose live subs are ALL
// dark/txDark gets a fresh sub on another link (any IP), at most once per
// HS2_L507_EVERY_MS. Lab1 l512 trace (l2A, FAULT=half, call conn
// 103e53d516c0c3dd): its three subs all sat in the blackholed half; the conn
// has no records ring (rscCap false), so darkcall's no-candidate rescue is not
// eligible, l487's kick added no sub (the manager counts the dark subs as
// live) and l507 needs every sub on one Iran IP: nothing happened for 9 s
// until the blackhole ended (+ the dark links' RTO backoff tail: l510b
// i8B/j4A 18 s). The new sub is then darkcall's candidate (cs194 switch).
var l512AllDark atomic.Bool

func init() { l512AllDark.Store(envBoolDefault("HS2_L512_ALLDARK", false)) }

var l512ADStat struct {
	all    atomic.Uint64 // call visits with every live sub dark/txDark
	opened atomic.Uint64 // fresh subs asked
	busy   atomic.Uint64 // an open in progress / rate bound
}

func l512ADLogPart() string {
	if !l512AllDark.Load() {
		return ""
	}
	return fmt.Sprintf(" · l512 alldark %d opened %d busy %d", l512ADStat.all.Load(), l512ADStat.opened.Load(), l512ADStat.busy.Load())
}

// l512AllDarkOf: every live sub is dark or txDark (none: false).
func l512AllDarkOf(live []*msub) bool {
	if len(live) == 0 {
		return false
	}
	for _, s := range live {
		if !s.dc.isDark && !s.dc.txDark {
			return false
		}
	}
	return true
}

// l512AllDarkLocked (Iran, a call visit, under m.mu, after dcLookLocked).
func (m *mConn) l512AllDarkLocked(live []*msub, now time.Time) {
	if !l512AllDark.Load() || !m.iran || m.ended || m.closing || m.peerFin || m.wclosed || m.handshaking || !l512AllDarkOf(live) {
		return
	}
	l512ADStat.all.Add(1)
	if m.lightOpening || now.Before(m.lightRetryAt) || now.Before(m.l507At) || m.open == nil {
		l512ADStat.busy.Add(1)
		return
	}
	m.l507At = now.Add(l507Every)
	m.lightOpening = true
	avoid := make([]any, 0, len(live)+len(m.deadKeys))
	for _, s := range live {
		avoid = append(avoid, avoidKey(s.key))
	}
	avoid = append(avoid, m.deadAvoidLocked()...)
	if l512LiveOpen.Load() {
		avoid = append(avoid, l512LiveMark{})
	}
	n := l512ADStat.opened.Add(1)
	m.tr.ev("l512: every call sub dark: open a fresh sub")
	if n <= 200 || n%100 == 0 {
		log.Printf("%x l512 alldark iran=true subs %d%s", m.id, len(live), l512ADLogPart())
	}
	go m.openLight(avoid)
}

// HS2_L512_LIVEOPEN (Iran, default off): the subs ALLDARK and l507's hedge
// open go only on a demonstrably live link — the SAMEPATH proof on the
// link's meter: a read within HS2_L512_FRESH_MS, no write unanswered for as
// long, not b399-stalled, not degraded/draining/suspect. No such link: no
// open (retried at the next HS2_L507_EVERY_MS). Lab1 l512 o4C: ALLDARK's
// sub went on a link already dark ("rdAge=2705ms bo=2 unacked=70"), dark
// 1.2 s later; the open itself reached the exit 8 s late; l507's hedge open
// in the same event had rdAge 2500ms (l497's "fresh" allows 3.5 s idle).
var l512LiveOpen atomic.Bool

func init() { l512LiveOpen.Store(envBoolDefault("HS2_L512_LIVEOPEN", false)) }

var l512LOStat struct {
	picked atomic.Uint64 // live link found
	nocand atomic.Uint64 // none: no open
}

func l512LOLogPart() string {
	if !l512LiveOpen.Load() {
		return ""
	}
	return fmt.Sprintf(" · l512 liveopen picked %d nocand %d", l512LOStat.picked.Load(), l512LOStat.nocand.Load())
}

// l512LiveMark in an avoid list asks the call opener for a live link only.
type l512LiveMark struct{}

func takeL512LiveMark(avoid []any) ([]any, bool) {
	for i, a := range avoid {
		if _, ok := a.(l512LiveMark); ok {
			return append(avoid[:i:i], avoid[i+1:]...), true
		}
	}
	return avoid, false
}

// l512LinkLive: the link's meter proves it live now (see HS2_L512_LIVEOPEN).
func l512LinkLive(ml *managedLink, nowc int64) bool {
	if ml == nil || ml.mtr == nil || b399Stalled(ml) || ml.degraded || ml.draining || ml.suspect {
		return false
	}
	return l512MeterLive(ml.mtr.lastRd.Load(), ml.mtr.lastWr.Load(), ml.mtr.pendSince.Load(), nowc, l512Fresh)
}

// l512MeterLive: a read within fresh, and no write pending (written after
// the last read) for fresh or longer.
func l512MeterLive(rd, wr, pend, nowc int64, fresh time.Duration) bool {
	if rd == 0 || time.Duration(nowc-rd) >= fresh {
		return false
	}
	if wr > rd && pend != 0 && time.Duration(nowc-pend) >= fresh {
		return false
	}
	return true
}

// l512PickLiveLocked (LinkManager.mu held): a live call link passing also.
func (m *LinkManager) l512PickLiveLocked(avoid []any, pool *peerInfo, also func(*managedLink) bool) *managedLink {
	nowc := l497Now()
	ml := m.pickCallRescueLocked(avoid, pool, func(ml *managedLink) bool {
		return l512LinkLive(ml, nowc) && (also == nil || also(ml))
	})
	if ml == nil {
		l512LOStat.nocand.Add(1)
	} else {
		l512LOStat.picked.Add(1)
	}
	return ml
}
