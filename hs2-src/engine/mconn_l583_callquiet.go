package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// l583 HS2_L583_CALLQUIET (default off; both sides, no wire change).
//
// Lab1 l578 BC1 (seven of eight Iran IPs cut, 40 calls): four calls were
// silent for 2.4 to 2.7 s. In all four the exit's primary and its second sub
// were cut in the same instant. b342 saw the primary stalled for 400 ms and
// the second sub for 200 ms (one tick later, not better), and switched to it;
// a fresh sub on a sound link joined 0.8 s later, but the new primary had no
// RTO evidence (backoff 0), so darkcallGap held the next switch for 3 s.
// Iran's switch to the fresh sub sent no XS: its silent-receive scan had
// found no candidate in the same visit and had stamped xs.sentAt.
//
// With the key on, for calls only:
//   - b342 does not switch to a sub whose link is quiet: bytes in flight, no
//     ack progress for a whole tick and nothing read for max(150 ms, 2 srtt).
//     darkcall's own switch (a proven dark primary) takes one only when there
//     is nothing better;
//   - when the sub the last switch went to is quiet for b342's threshold, the
//     next switch waits l583Gap, not darkcallGap, and only a sub whose link
//     was read since that switch, within l583Fresh, is taken. At most
//     l583Max such switches until darkcallGap passes without one, so a call
//     cannot flap;
//   - a scan without a candidate does not hold back the XS of a switch.
var l583On atomic.Bool

func init() { l583On.Store(envBoolDefault("HS2_L583_CALLQUIET", false)) }

const (
	l583QuietMin = 150 * time.Millisecond // under one tick (200 ms)
	l583Fresh    = 300 * time.Millisecond
	l583Gap      = 600 * time.Millisecond
	l583Scan     = 400 * time.Millisecond
	l583Max      = 2
)

var l583Stat struct{ skip, early, held, scan atomic.Uint64 }

func l583LogPart() string {
	return fmt.Sprintf(" | l583 callquiet %v skip %d early %d held %d scan %d", l583On.Load(),
		l583Stat.skip.Load(), l583Stat.early.Load(), l583Stat.held.Load(), l583Stat.scan.Load())
}

// l583QuietFor: s's link has bytes in flight and shows neither ack progress
// nor a read for d.
func l583QuietFor(s *msub, now time.Time, nowc int64, d time.Duration) bool {
	x := &s.dc
	return x.ok && x.unacked > 0 && now.Sub(x.ackAt) >= d && (x.lastRd == 0 || time.Duration(nowc-x.lastRd) >= d)
}

// l583Quiet (a switch's candidate, after this visit's looks).
func l583Quiet(s *msub, now time.Time, nowc int64) bool {
	if !l583On.Load() || !l583QuietFor(s, now, nowc, l583QuietMin) {
		return false
	}
	if r, ok := b342SRTT(s.dc.tc); ok && 2*r > l583QuietMin && !l583QuietFor(s, now, nowc, 2*r) {
		return false
	}
	l583Stat.skip.Add(1)
	return true
}

// l583EarlyLocked (a call's visit inside darkcallGap, under m.mu): the switch
// off the sub the last one went to; true when it switched.
func (m *mConn) l583EarlyLocked(p *msub, live []*msub, now time.Time, nowc int64, next uint64) bool {
	d := &m.dc
	if !l583On.Load() || p == nil || p != d.lastTo || p.dead || p.retired || now.Sub(d.last) < l583Gap ||
		!l583QuietFor(p, now, nowc, time.Duration(b342FloorNs.Load())) || !l583QuietFor(p, now, nowc, b342Thresh(p)) {
		return false
	}
	since := now.Sub(d.last)
	var cand []*msub
	for _, s := range live {
		if s != p && s.dc.lastRd != 0 && time.Duration(nowc-s.dc.lastRd) < min(l583Fresh, since) {
			cand = append(cand, s)
		}
	}
	to := m.b342PickLocked(p, cand, now, nowc, now.Sub(p.dc.ackAt))
	if to == nil {
		return false
	}
	if d.l583N >= l583Max {
		l583Stat.held.Add(1)
		return false
	}
	d.l583N++
	l583Stat.early.Add(1)
	m.dcLogf("%x darkcall l583 early iran=%v sub %d path %s noack %v, %v after the last switch -> sub %d path %s",
		m.id, m.iran, p.idx, p.dc.path, now.Sub(p.dc.ackAt).Round(time.Millisecond), since.Round(time.Millisecond), to.idx, to.dc.path)
	m.dcSwitchLocked(p, to, now, next)
	m.xsSendLocked(to, now, false)
	return true
}
