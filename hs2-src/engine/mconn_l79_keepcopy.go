package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// l79 HS2_L79_KEEPCOPY (on; =0 off; the exit only, the sender of a download; no
// wire change, any peer). Lab3, 23 cut blocks: broken downloads 46 -> 0, stalls
// over 3 s 80 -> 11; light messages over 200 ms in the 30 s after the cut x0.97
// (one-sided 95 % bound 1.09), over 500 ms x0.93 (1.03), and the same against
// "off" with a client that fetches the rest again at once (equal load). The
// x1.12 of the first 12 pairs was noise: two "off" runs differ x0.3 to x3.
//
// Lab3 step 74, some of seven paths going dark under 10 paced downloads: in
// most runs 1 to 4 downloads stood still for 10 to 40 s and broke. Every one
// traced had the same chain: the conn had opened hedged (records from byte 0),
// so it had no records ring (rscCap false); past 256 KB (subResendScope) no
// chunk was kept; its one primary sub held 0.1 to 1.2 MB the peer had not
// read. A live sub joined within a second, but there was nothing to send on
// it: "l493s: no kept copy: move held", and when TCP gave the dark link up
// (about 21 s) "rescue-rst: ACK not covered", errMConnLost, RST.
//
// HS2_L604_DLKEEP keeps those chunks (a reference to the chunk the writer
// just wrote, not a copy) until the peer consumed them (the smux marks) and
// gives them to a live sub, paced (l607), once the link is dark. It was never
// turned on. This key is its exit half with the bounds production needs:
//
//   - a conn with a records ring is left to the ring (l543): one copy, not two;
//   - one budget for the process, l79Max (HS2_L79_BUDGET_MB; unset: RAM/10 in
//     64 MB..2 GB), and a cap per conn (l79ConnCap);
//   - admission per conn, not per write: a refused write leaves a hole in the
//     copy, and a copy with a hole saves nothing. A conn over its cap, or that
//     finds the budget spent, lets go of all it kept and keeps nothing for its
//     next l79Rest bytes; the others stay whole. No conn joins above 7/8 of
//     the budget. A conn that is out behaves as with the key off.
var l79On atomic.Bool

var l79Max atomic.Int64

const (
	l79ConnBig   = 16 << 20 // smux's largest automatic window
	l79ConnSmall = 6 << 20  // past half of the budget
	l79Rest      = 32 << 20
)

// l79PieceMin: the least a resend visit gives a link (l79Fit).
const l79PieceMin = 32 << 10

var l79FitOn = envBoolDefault("HS2_L79_FIT", true)

// l79Fit: what to's socket can put on the wire now (its window less what is in
// flight or unsent; -1: not known). A resend piece past it waits in the
// kernel, where no light frame can overtake it: lab3, 256 KB on a link with a
// window of 24 to 29 segments is some 0.5 s for every light user of that link.
// (A var: tests replace it.)
var l79Fit = func(to *msub) int {
	if !l79FitOn {
		return -1
	}
	tc := subTCP(to)
	if tc == nil {
		return -1
	}
	st, ok := tcpStats(tc)
	if !ok || st.sndMss == 0 {
		return -1
	}
	return max((int(st.cwnd)-int(st.unacked))*int(st.sndMss)-int(st.notsent), 0)
}

var l79Stat struct {
	full atomic.Uint64 // conns that left or stayed out: the budget
	conn atomic.Uint64 // ... their own cap
}

// l79State in mConn (under m.mu).
type l79State struct {
	l79Out uint64 // keeps nothing while sendOff is below this
	l79Has bool   // this key kept chunks of it: a ring that comes later changes nothing
}

func init() {
	l79On.Store(envBoolDefault("HS2_L79_KEEPCOPY", true))
	b := int64(envIntDefault("HS2_L79_BUDGET_MB", 0)) << 20
	if b <= 0 {
		b = min(max(rescueMemTotal()/10, 64<<20), 2048<<20)
	}
	l79Max.Store(b)
}

func l79LogPart() string {
	return fmt.Sprintf(" · l79 keepcopy %v now %d KB of %d MB out: full %d conncap %d", l79On.Load(), l595Stat.kept.Load()>>10, l79Max.Load()>>20, l79Stat.full.Load(), l79Stat.conn.Load())
}

// dlKeepOn: the exit keeps what its downloads have in flight.
func dlKeepOn() bool { return l604On.Load() || l79On.Load() }

// l79InLocked (the exit, under m.mu): this key covers m now. l79Has: a sub's
// death arms a ring (l597ArmLocked sets rscCap) just before the kept chunks are
// looked for; without it every such death was a reset (lab3 g1, g2).
func (m *mConn) l79InLocked() bool {
	return l79On.Load() && m.sendOff >= m.l79Out && (m.l79Has || !m.rscCap || !l543On.Load())
}

// l79ConnCap: the most one conn keeps.
func l79ConnCap() int {
	if l595Stat.kept.Load() >= l79Max.Load()/2 {
		return l79ConnSmall
	}
	return l79ConnBig
}

// l79RoomLocked (subKeepRoomLocked): the chunks just written may be kept.
func (m *mConn) l79RoomLocked() bool {
	lim := l79Max.Load()
	if m.keptBytes == 0 {
		lim -= lim / 8
	}
	if l595Stat.kept.Load() <= lim {
		m.l79Has = true
		return true
	}
	m.l79LeaveLocked(&l79Stat.full)
	return false
}

// l79LeaveLocked: m lets go of every chunk it kept and keeps nothing for
// l79Rest bytes. Each live sub gets a gap: its death takes the old rule.
func (m *mConn) l79LeaveLocked(why *atomic.Uint64) {
	why.Add(1)
	m.l79Out = m.sendOff + l79Rest
	now := time.Now()
	for _, s := range m.subs {
		if s.dead {
			continue
		}
		subGapLocked(s, now)
		if len(s.sent) > 0 {
			m.dropSentLocked(s, len(s.sent))
		}
	}
	m.keepIdleArmLocked() // a tick heals the gaps
}
