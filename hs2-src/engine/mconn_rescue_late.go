package engine

import (
	"os"
	"sync/atomic"
	"time"
)

// HS2_RESCUE_LATE (default on, =0 off; Kharej only, no wire change): a RESCUE
// that arrives after its own retry.
//
// Iran's first RESCUE sits on a link that stands, the retry's goes by another
// link and is answered, then the first one arrives. Both say the same (Bi, Ri)
// and Kharej numbers subs in the order they arrive, so rescueRepeatLocked took
// the late one for a new retry: it moved to that join and closed the one Iran
// is on, and Iran's connection ended with "every sub died" (lab2 stage 16: 7
// connections of 40 in one cut; rc15p29 has it, too).
//
// Nothing on the wire tells the two apart when the repeat arrives, so neither
// join is given up then. The repeat is answered as before and leads as before,
// and the joins already there stay and get copies. Iran reads every rescue join
// until the end, so whichever is the abandoned one, no byte is lost, and it
// costs copies only. What tells them apart later: the retry resends all that
// went before it, so only the join Iran is on ever carries an offset the other
// never does. That one becomes the primary.
//
// The records rescue (RREC) had the same flaw (lab2 stage 18, rc15p30: 9 asked,
// 9 served, 6 answers taken, 3 connections ended by "every sub died"). Its two
// offsets only grow, so one below the last served pair is late for certain; an
// equal pair (nothing moved in between) is handled as above.
//
// Until then the old joins' death ends nothing (as after rs169's switch).
var rescueLateOn atomic.Bool

func init() { rescueLateOn.Store(os.Getenv("HS2_RESCUE_LATE") != "0") }

// rescueLateLook: records within this of the repeat may still be on their way
// on the other join.
const rescueLateLook = time.Second

var rescueLateStat struct {
	kept  atomic.Uint64 // repeats that left the earlier joins open
	moved atomic.Uint64 // late for certain when they arrived
	late  atomic.Uint64 // found to be the first RESCUE: the earlier join leads again
	retry atomic.Uint64 // found to be the retry
}

func rescueLateLogPart() string {
	s := &rescueLateStat
	return " · late kept " + u64s(s.kept.Load()) + " moved " + u64s(s.moved.Load()) + " first " + u64s(s.late.Load()) + " retry " + u64s(s.retry.Load())
}

type lateState struct {
	rscLate      atomic.Pointer[rescueLate]
	rrSrv        bool   // Kharej, under mu: an RREC was served,
	rrSBi, rrSRi uint64 // ... the last one with these offsets,
	rrSSub       *msub  // ... on this join
}

// rescueLate: a repeat not yet told apart (under m.mu).
type rescueLate struct {
	s            *msub   // the repeat's join
	old          []*msub // the ones there before
	at           time.Time
	off          uint64 // sendOff then
	sEnd, oldEnd uint64 // end of the newest DATA read on each since
}

// rescueLateKeepLocked (Kharej, under mu, rescueRepeatLocked, the ring covers
// all): s leads, the other joins stay. false: the key is off.
func (m *mConn) rescueLateKeepLocked(s *msub) bool {
	if !rescueLateOn.Load() {
		return false
	}
	d := &rescueLate{s: s, at: time.Now(), off: m.sendOff}
	for _, x := range m.subs {
		if x == s || x.bulk.Load() || x.dead || x.retired {
			continue
		}
		d.old = append(d.old, x)
	}
	if len(d.old) == 0 {
		return false
	}
	rescueLateStat.kept.Add(1)
	if m.mode != planeLight || m.stN > 0 { // Iran had the answer and went on
		rescueLateStat.moved.Add(1)
		s.rrAband = true
		return true
	}
	for _, x := range d.old {
		x.rrAband = true // all it holds is on s, too
	}
	m.prefPrimary = s
	m.rscLate.Store(d)
	return true
}

// rescueLateRx (Kharej, deliver, while a repeat is not told apart): DATA up to end read on s.
func (m *mConn) rescueLateRx(d *rescueLate, s *msub, end uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rscLate.Load() != d {
		return
	}
	var mine, other uint64
	if s == d.s {
		d.sEnd = max(d.sEnd, end)
		mine, other = d.sEnd, d.oldEnd
	} else {
		d.oldEnd = max(d.oldEnd, end)
		mine, other = d.oldEnd, d.sEnd
	}
	if mine <= other || time.Since(d.at) < rescueLateLook {
		return
	}
	m.rscLate.Store(nil)
	if s == d.s {
		rescueLateStat.retry.Add(1)
		return // it leads already; the others keep their mark
	}
	rescueLateStat.late.Add(1)
	m.rescueLateBackLocked(d, s)
	rtrace("%x exit: the repeated RESCUE was the late first one, sub %d leads", m.id, s.idx)
}

// rescueLateBackLocked: Iran is on the earlier joins; to leads.
func (m *mConn) rescueLateBackLocked(d *rescueLate, to *msub) {
	whole := true // they have every byte that is on d.s
	for _, x := range d.old {
		x.rrAband = false
		whole = whole && x.missEnd <= d.off
	}
	d.s.rrAband = whole
	m.prefPrimary = to
	m.setPrimaryLocked()
	m.tr.ev("rescue: the repeat on sub %d was the late first RESCUE, sub %d leads", d.s.idx, to.idx)
	m.sendCond.Broadcast()
}

// rescueLateGoneLocked (under mu, subGone, before its accounting): the repeat's
// join died before it was told apart: the earlier ones carry on.
func (m *mConn) rescueLateGoneLocked(s *msub) {
	d := m.rscLate.Load()
	if d == nil || s != d.s {
		return
	}
	m.rscLate.Store(nil)
	for _, x := range d.old {
		if !x.dead && !x.retired {
			m.rescueLateBackLocked(d, x)
			return
		}
	}
}

// rrLateLocked (Kharej, onRRescue, under mu): RREC(bi, ri) on s was sent before
// the last one served: nothing to answer, its join only gets copies.
func (m *mConn) rrLateLocked(s *msub, bi, ri uint64) bool {
	if !rescueLateOn.Load() || !m.rrSrv || s == m.rrSSub ||
		!(bi < m.rrSBi || ri < m.rrSRi || bi == m.rrSBi && ri == m.rrSRi && (m.stN > 0 || m.mode != planeLight)) {
		return false
	}
	s.rrAband = true
	rescueLateStat.moved.Add(1)
	rtrace("%x exit RREC(%d,%d) after RREC(%d,%d): late, ignored", m.id, bi, ri, m.rrSBi, m.rrSRi)
	return true
}

// rrLateServedLocked (Kharej, onRRescue, under mu): RREC(bi, ri) is served on
// s; true: it repeats the last one's offsets, so the joins there stay.
func (m *mConn) rrLateServedLocked(s *msub, bi, ri uint64) bool {
	again := m.rrSrv && bi == m.rrSBi && ri == m.rrSRi && s != m.rrSSub
	m.rrSrv, m.rrSBi, m.rrSRi, m.rrSSub = true, bi, ri, s
	return again && m.rescueLateKeepLocked(s)
}
