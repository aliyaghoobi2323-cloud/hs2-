package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// l598 HS2_L598_SECONDSW (default on; each side its own sending direction,
// no wire change).
//
// Gate rc15p19 item 4-b (lab3 XB11, XA20, XA24): a call's primary and second
// sub were cut in the same instant. b342 saw the primary without an ack for
// 400 ms and the second sub for 200 ms (one tick behind, so "better") and
// switched to it. A fresh sub on a sound link joined 0.8 s later (the peer
// moved to it at once), but the new primary's link had backoff 0 (its RTO is
// long), so it was not DARK, cs194's bypass did not apply and darkcallGap
// held the next switch for 3 s: the call was silent for 2.3 to 2.5 s.
//
// With the key a call's switch does not wait for darkcallGap when ALL hold:
//   - the primary is the sub the last switch went to, that switch is at least
//     l598Min old, and the sub's link has bytes in flight, no ack progress and
//     nothing read at all (keepalives included) for l598Dead (1 s), whatever
//     its backoff. A lossy link that is alive reads something every RTT;
//   - another sub passes b342's candidate test and its link was read within
//     l598Fresh.
//
// Bound: at most l598Max such switches per connection in any l598Win, so
// links that die and return in turn cannot make a call flap. l583 (CALLQUIET,
// off) also changed the choice of the first switch and acted after 300 ms;
// this key does neither.
var l598On atomic.Bool

func init() { l598On.Store(envBoolDefault("HS2_L598_SECONDSW", true)) }

const (
	l598Min   = 600 * time.Millisecond
	l598Dead  = time.Second
	l598Fresh = 300 * time.Millisecond
	l598Win   = 10 * time.Second
	l598Max   = 2
)

// l598Conn (dcConn, under m.mu).
type l598Conn struct {
	to *msub              // the sub the last action made primary (nil: a rescue)
	at [l598Max]time.Time // the last early switches, oldest first
}

var l598Stat struct {
	sw     atomic.Uint64 // early switches
	noCand atomic.Uint64 // visits with a dead target and no sound sub
	held   atomic.Uint64 // visits held by the bound
}

func l598LogPart() string {
	return fmt.Sprintf(" | l598 secondsw %v sw %d nocand %d held %d", l598On.Load(),
		l598Stat.sw.Load(), l598Stat.noCand.Load(), l598Stat.held.Load())
}

// l598SecondLocked (a call's visit inside darkcallGap, under m.mu, after this
// visit's looks): the switch off a dead target; true when it switched.
func (m *mConn) l598SecondLocked(p *msub, live []*msub, now time.Time, nowc int64, next uint64) bool {
	d := &m.dc
	if !l598On.Load() || p == nil || p != d.l598.to || p.dead || p.retired || now.Sub(d.last) < l598Min {
		return false
	}
	x := &p.dc
	if !x.ok || x.unacked == 0 || now.Sub(x.ackAt) < l598Dead ||
		x.lastRd == 0 || time.Duration(nowc-x.lastRd) < l598Dead {
		return false
	}
	cand := make([]*msub, 0, len(live))
	for _, s := range live {
		if s != p && s.dc.lastRd != 0 && time.Duration(nowc-s.dc.lastRd) < l598Fresh {
			cand = append(cand, s)
		}
	}
	to := m.b342PickLocked(p, cand, now, nowc, now.Sub(x.ackAt))
	if to == nil {
		l598Stat.noCand.Add(1)
		return false
	}
	if t := d.l598.at[0]; !t.IsZero() && now.Sub(t) < l598Win {
		l598Stat.held.Add(1)
		return false
	}
	copy(d.l598.at[:], d.l598.at[1:])
	d.l598.at[l598Max-1] = now
	l598Stat.sw.Add(1)
	m.dcLogf("%x darkcall l598 second iran=%v sub %d path %s noack %v backoff %d, %v after the last switch -> sub %d path %s",
		m.id, m.iran, p.idx, x.path, now.Sub(x.ackAt).Round(time.Millisecond), x.backoff,
		now.Sub(d.last).Round(time.Millisecond), to.idx, to.dc.path)
	m.dcSwitchLocked(p, to, now, next)
	m.xsSendLocked(to, now, false) // xs261: the peer leaves p too
	return true
}
