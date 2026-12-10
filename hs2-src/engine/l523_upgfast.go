package engine

import (
	"errors"
	"log"
	"sync/atomic"
	"time"
)

// l523 HS2_L523_UPGFAST (default off; Iran side; no wire change).
//
// prod-1209e: heavy conns whose raw -> records upgrade sub died 3 times in a
// row, each 100-500 ms after it opened, ended with "every sub died"; the exit
// never logged those conn ids (no "exit kept" line, tomb refused unchanged).
// Code reading: the only way an exit closes a join sub bare (FIN, nothing
// written) within an RTT is attachWith on a connection that is ended or
// closing (mconn.go: "if m.ended || m.closing { sub.Close() }") — the exit's
// side of the conn is already over (its target ended; it waits only for the
// close / tbl.remove). A missing id answers a join with an RST (jm271, rr156),
// which ends the conn at once (errMConnReset) and never reaches upgsafe. So a
// fresh sub that the peer FINs with nothing received while its link lives is
// a refusal: every retry meets the same ending conn, and upgsafe only adds
// up to 3 sub opens and seconds of gated light data before the same end.
//
// Observe (always, log only): such deaths of a handshake sub are counted
// ("l523_seen" in the status JSON b449j_upgsafe map).
// With the key: the first one ends the connection with errL523UpgNoConn
// (distinct end reason) instead of another UPGRADE try; counted as
// "l523_noconn".
var l523UpgFast atomic.Bool

func init() { l523UpgFast.Store(envBoolDefault("HS2_L523_UPGFAST", false)) }

// l523RefuseWin: a refusal comes within an RTT or so of the open; a sub that
// lived longer and then got a FIN is not taken as one.
var l523RefuseWin = 3 * time.Second

var errL523UpgNoConn = errors.New("mconn: upgsafe: peer has no conn")

var l523Stat struct {
	seen   atomic.Uint64 // handshake sub deaths of refusal type (peer FIN, nothing received, link alive)
	noconn atomic.Uint64 // connections ended by the key on such a death
	logSec atomic.Int64
	logSup atomic.Int64
}

// l523PeerFin: the sub's stream got the peer's FIN while its link lives.
func l523PeerFin(rw mSub) bool {
	ms, ok := rw.(*mconnSub)
	if !ok {
		return false
	}
	pf, ok := ms.stream.(interface{ PeerFin() bool })
	return ok && pf.PeerFin()
}

// l523RefusedLocked (subGone, m.handshaking, s removed, Iran): true when s's
// death is a refusal and the key is on — the caller ends the connection with
// errL523UpgNoConn. Caller holds m.mu.
func (m *mConn) l523RefusedLocked(s *msub) bool {
	if !m.iran || !m.upgSafeOn() || m.raw1 == nil || s == m.raw1 || m.raw1.dead || m.closing {
		return false
	}
	if s.l485Join == 0 || s.lastRecv.Load() != s.l485Join || monoNano(time.Now())-s.l485Join > int64(l523RefuseWin) {
		return false
	}
	if !l523PeerFin(s.rw) {
		return false
	}
	l523Stat.seen.Add(1)
	on := l523UpgFast.Load()
	if on {
		l523Stat.noconn.Add(1)
	}
	now := time.Now().Unix()
	if old := l523Stat.logSec.Load(); old != now && l523Stat.logSec.CompareAndSwap(old, now) {
		log.Printf("l523 upgfast %x: handshake sub %d refused by the peer (FIN, nothing received, link alive; try %d) — ending=%v (HS2_L523_UPGFAST); %d more suppressed",
			m.id&0xffffff, s.idx, m.hsTries, on, l523Stat.logSup.Swap(0))
	} else {
		l523Stat.logSup.Add(1)
	}
	if on {
		m.tr.ev("l523: handshake sub %d refused, ending (peer has no conn)", s.idx)
	}
	return on
}

// L523UpgSnap: HS2_L523_UPGFAST totals since start.
type L523UpgSnap struct{ Seen, NoConn uint64 }

func l523UpgSnap() L523UpgSnap {
	return L523UpgSnap{Seen: l523Stat.seen.Load(), NoConn: l523Stat.noconn.Load()}
}

// ---- l523: CALLDIV counters for the status file and the mem line -------

// L517CallDivSnap: HS2_L517_CALLDIV totals since start (On: the key).
type L517CallDivSnap struct {
	On                            bool
	Marks, Both, Iran, Fall, None uint64
}

// L517CallDivObserved returns the CALLDIV counters now.
func L517CallDivObserved() L517CallDivSnap {
	return L517CallDivSnap{On: l517Div.Load(), Marks: l517Stat.marks.Load(), Both: l517Stat.both.Load(),
		Iran: l517Stat.iran.Load(), Fall: l517Stat.fall.Load(), None: l517Stat.none.Load()}
}
