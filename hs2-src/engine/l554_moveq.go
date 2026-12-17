package engine

import (
	"fmt"
	"sync/atomic"
)

// ---- l554 HS2_L554_MOVEQ (default on since rc15p12; the sending side) ------------------
//
// l553 r12B (lab2, HEAVYKEEP on, 30 s cut of one Iran IP): a heavy lite
// download's exit primary (sub 0) rode the cut path. Its writer sat blocked
// on the dead socket with one 49141 B chunk (cur) and nothing else; the
// peer had every byte below it (sent 259329002, received 259279861). darkcall
// did not switch this conn (cs226 lite switched 0), l493 SAFEMOVE held the
// keep=false move for its 30 s cap, then b449's hard move ended sub 0:
// subGone counted the chunk's copies to 0 ("lost=true") and the conn was
// reset ("a sub died holding the only copy"), 1.4 s before the cut ended.
// Rescue-rst asked nothing (its base rules did not allow this conn), and
// HEAVYKEEP's ring is not read on this path at all, only by darkcall's switch.
//
// But the bytes were not lost: the chunk was still in memory (the writer and
// the sub's queue hold references). Only the move threw them away.
//
// Now, with the key, b449's hard move (keep=false) first gives the sub that
// takes over every DATA/FIN chunk the stuck primary holds (cur, curMore, its
// queue, in offset order): one more copy each, so subGone finds a copy left
// and the conn lives. Bytes the primary already wrote into its socket and the
// peer has not consumed (TCP ack marks, as darkcall reads them) are resent
// from the records ring when it holds them (HEAVYKEEP sizes it for that);
// when it does not, the reader's gap rules decide as before. The peer's
// reassembly drops offsets it already has (the same as dup), so nothing is
// delivered twice. The wire is unchanged.
//
// And such a covered move is not held by l493 SAFEMOVE (l554CoverLocked):
// it loses nothing, so it runs at b449HardFor instead of the 30 s cap.
//
// Counters on the rescue-rec line: "l554 moveq on B moves N covered N
// chunks N (KB) unc N ringok N ringmiss N nohold N".

var (
	l554MoveQ atomic.Bool
	l554Stat  struct {
		moves, chunks, kb, unc, ringOK, ringMiss, covered, noHold, noTgt atomic.Uint64
	}
)

func init() {
	l554MoveQ.Store(envBoolDefault("HS2_L554_MOVEQ", true))
}

// l554CoverLocked (under m.mu): with the key, the peer provably lacks no
// byte below p's first chunk, or the records ring holds what it lacks; then
// a b449 move of p loses nothing and SAFEMOVE need not hold it (l553 s5B:
// held 30 s, the peer's gap timer reset the conn 1.3 s before the cap).
func (m *mConn) l554CoverLocked(p *msub) bool {
	if !l554MoveQ.Load() || p == nil || m.subResendTargetLocked(p) == nil {
		return false
	}
	w, c, known := darkcallMarks(p)
	if !known {
		return false
	}
	unc := uint64(w - c) // uint32 wrap
	if unc == 0 {
		return true
	}
	lo := l554FirstOffLocked(m, p)
	if unc > lo || !m.rscCap {
		return false
	}
	m.rkMu.Lock()
	defer m.rkMu.Unlock()
	return m.rk.on && m.rkEnd >= lo && m.rkEnd-uint64(m.rk.n) <= lo-unc
}

func l554FirstOffLocked(m *mConn, p *msub) uint64 {
	if c := p.cur; c != nil && c.seq() {
		return c.off
	}
	for _, c := range p.curMore {
		if c.seq() {
			return c.off
		}
	}
	for _, c := range p.q {
		if c.seq() {
			return c.off
		}
	}
	return m.sendOff
}

// l554MoveLocked (under m.mu, b449MoveLocked with keep=false): alt gets a
// copy of what the stuck primary p holds.
// True (covered: the peer lacks nothing below p's chunks, or the ring
// resent it): p is not ended. Like darkcall's switch, alt becomes the
// primary and p stays (its writer resumes or the link dies on its own; its
// chunks have a second copy on alt). Ending p made the peer's sub die too,
// and the peer's holeRecent rule then reset the conn (TestL554MoveQNoReset).
func (m *mConn) l554MoveLocked(p, alt *msub) bool {
	if !l554MoveQ.Load() || p == nil {
		return false
	}
	// l554 c9C: b449's any-other-sub was on the cut path; the moved bytes
	// (12 MB from the ring) then stuck there. Only a fresh sub on another
	// link (the sub resend's own target rule) takes them; else the old move.
	alt = m.subResendTargetLocked(p)
	if alt == nil || alt == p || alt.dead {
		l554Stat.noTgt.Add(1)
		return false
	}
	var cs []*mchunk
	if c := p.cur; c != nil && c.seq() {
		cs = append(cs, c)
	}
	for _, c := range p.curMore {
		if c.seq() {
			cs = append(cs, c)
		}
	}
	for _, c := range p.q {
		if c.seq() {
			cs = append(cs, c)
		}
	}
	lo := m.sendOff
	if len(cs) > 0 {
		lo = cs[0].off
	}
	// the bytes written into p's socket that the peer has not consumed
	var unc uint64
	w, c, known := darkcallMarks(p)
	if known {
		unc = uint64(w - c) // uint32 wrap
	}
	covered := known && unc == 0
	if unc > 0 && unc <= lo {
		l554Stat.unc.Add(1)
		from := lo - unc
		got := false
		if m.rscCap {
			m.rkMu.Lock()
			if m.rk.on && m.rkEnd >= lo && m.rkEnd-uint64(m.rk.n) <= from {
				if data, ok := m.rrRangeLocked(from, lo); ok {
					pushResendLocked(alt, from, data)
					got = true
				}
			}
			m.rkMu.Unlock()
		}
		if got {
			covered = true
			l554Stat.ringOK.Add(1)
		} else {
			l554Stat.ringMiss.Add(1)
		}
	}
	// new writes go to alt from now on, not onto p before subGone runs
	m.prefPrimary = alt
	m.setPrimaryLocked()
	// the peer lacks nothing below lo (or the ring resent it): this death
	// leaves no hole, so subGone's holeRecent rule does not reset the conn
	p.l554Moved = covered
	n := 0
	for _, c := range cs {
		alt.push(c)
		n += c.n
	}
	l554Stat.moves.Add(1)
	if covered {
		l554Stat.covered.Add(1)
	}
	l554Stat.chunks.Add(uint64(len(cs)))
	l554Stat.kb.Add(uint64(n) >> 10)
	m.tr.ev("l554 moveq: primary %d -> %d: %d chunks %d B from %d, unc %d covered %v", p.idx, alt.idx, len(cs), n, lo, unc, covered)
	m.sendCond.Broadcast()
	return covered
}

func l554LogPart() string {
	s := &l554Stat
	return fmt.Sprintf(" · l554 moveq on %v moves %d covered %d chunks %d (%d KB) unc %d ringok %d ringmiss %d nohold %d notgt %d",
		l554MoveQ.Load(), s.moves.Load(), s.covered.Load(), s.chunks.Load(), s.kb.Load(), s.unc.Load(), s.ringOK.Load(), s.ringMiss.Load(), s.noHold.Load(), s.noTgt.Load())
}
