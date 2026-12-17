package engine

import (
	"log"
	"sync/atomic"
	"time"
)

// l540 LASTOPEN (with HS2_L537_LASTSUB; HS2_L540_LASTOPEN=0 turns this part
// off): the edge l538 left open. l537LastRetireLocked does nothing while a
// sub open is in flight (lightOpening / stOpening / bulkOpening): the open
// is expected to give the conn a sub. If that open FAILS (no link, the
// link's open error), the conn is left with 0 subs, not ended and no reason
// to open again: the l537 silent stall. Now the retired last sub is noted
// (l540Pend) and the manage tick, once no open is in flight, runs the
// every-sub-died path for it: the rr156 rescue on a fresh link (RRST role 5)
// or, when that is not possible, the end with errMConnSubsDied. An open
// that succeeded leaves a sub: the note is dropped and nothing changes.
var l540LastOpen atomic.Bool

func init() { l540LastOpen.Store(envBoolDefault("HS2_L540_LASTOPEN", true)) }

// l540PendPoll: while a note waits for an open to finish, the tick looks this often.
const l540PendPoll = 100 * time.Millisecond

var l540OpenStat struct {
	noted atomic.Uint64 // last retired sub gone while an open ran
	ran   atomic.Uint64 // ... the open failed: the every-sub-died path ran
}

// l540NotePendLocked (l537LastRetireLocked, m.mu held).
func (m *mConn) l540NotePendLocked(s *msub) {
	if !l540LastOpen.Load() {
		return
	}
	m.l540Pend = s
	l540OpenStat.noted.Add(1)
	m.tr.ev("l540: last sub %d retired while an open runs: decided after it", s.idx)
	m.kickMgr()
}

// l540LastOpenTickLocked (tick, m.mu held, m not ended): run = the noted
// conn has no sub and no open in flight; d = look again then (a note waits).
func (m *mConn) l540LastOpenTickLocked() (run bool, d time.Duration) {
	if m.l540Pend == nil {
		return false, 0
	}
	if !l540LastOpen.Load() || !l537LastSub.Load() || len(m.subs) > 0 || m.closing || m.peerFin || m.handshaking {
		m.l540Pend = nil // a sub joined (the open worked), or the conn is closing
		return false, 0
	}
	if m.lightOpening || m.stOpening || m.bulkOpening {
		return false, l540PendPoll
	}
	return true, 0
}

// l540LastOpenRun (no locks held): subGone's every-sub-died branch for the
// noted sub (rr156 rescue, else the end).
func (m *mConn) l540LastOpenRun() {
	m.mu.Lock()
	s := m.l540Pend
	m.l540Pend = nil
	if s == nil || m.ended || len(m.subs) > 0 {
		m.mu.Unlock()
		return
	}
	if n := l540OpenStat.ran.Add(1); n <= 20 || n%200 == 0 {
		log.Printf("mconn l540 lastopen: open failed after the last sub %d retired: every-sub-died path (%d so far)", s.idx, n)
	}
	m.tr.ev("l540: open failed, 0 subs: every-sub-died path for sub %d", s.idx)
	if m.rstAllDiedLocked(s) {
		m.noteDeadKeyLocked(s.key)
		m.mu.Unlock()
		m.kickMgr()
		return
	}
	m.mu.Unlock()
	m.end(errMConnSubsDied, false)
}
