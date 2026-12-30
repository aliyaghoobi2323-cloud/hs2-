package engine

import (
	"os"
	"time"
)

// HS2_TOU_FIRSTJOIN (default on, =0 off; Iran only, no wire change): the sub a
// connection opens after a UDP carrier's death may reach the exit before the
// connection's own first sub.
//
// Lab2 stage 6 (id fdb5cd193cf41a60, trace of both ends): a new connection
// without a hedge sub (the duplication budget was spent) had its first sub on a
// TCP link standing in loss recovery. HS2_TOU_RETRY opened a second one after a
// second, as a plain join. The exit had never seen the id: it waited
// mconnJoinWait for the first sub, refused the join with a reset, and Iran
// ended the connection at 6.1 s. The first sub arrived at 16 s.
//
// l499 has the answer for hedged connections: the hedge role, which creates the
// connection when the id is new and joins it when it is not. Here the same role
// goes out for an unhedged one, while links run in a UDP carrier or did lately, on
// l641's conditions, which are what keeps the destination from being dialled
// twice: nothing was heard of the connection from the exit, it is pinned to one
// exit process, and that process has the tombstones of ended ids (l502, l577).
// The late first sub then joins, or is refused by the tombstone. The connection
// must be a records one from its first byte (a raw first sub cannot join; its
// rescue has role 4 for this) and hold every byte it sent, which the new sub is
// given at once (l584): the exit may know nothing but this sub.
//
// Where the role cannot be used HS2_TOU_RETRY opens no extra sub.
var touFirstOn = os.Getenv("HS2_TOU_FIRSTJOIN") != "0"

// touFirstMark in an avoid list: the join goes with mconnRoleHedge, picked like
// any other join (a hedge open is skipped when picks queue, rc15c).
type touFirstMark struct{}

func takeTouFirstMark(avoid []any) ([]any, bool) {
	for i, a := range avoid {
		if _, ok := a.(touFirstMark); ok {
			return append(avoid[:i:i], avoid[i+1:]...), true
		}
	}
	return avoid, false
}

type touFirst byte

const (
	touFirstKnown touFirst = iota // the exit knows the connection, or the key is off: a plain join
	touFirstYes
	touFirstNo // it may not know it, and the role cannot be used
)

func (m *mConn) touFirstLocked() touFirst {
	if !touFirstOn || !m.iran || !m.rawBorn.IsZero() {
		return touFirstKnown
	}
	m.r.mu.Lock()
	known := m.r.next != 0 || len(m.r.ooo) != 0 || m.r.fin
	m.r.mu.Unlock()
	if known || m.peerFin {
		return touFirstKnown
	}
	for _, s := range m.subs {
		if ms, ok := s.rw.(*mconnSub); ok && ms.plainJoin {
			continue // the exit reads a join's header and then waits for the connection
		}
		if _, c, ok := darkcallMarks(s); ok && c > 0 {
			return touFirstKnown
		}
	}
	if m.sendOff > l584Bytes || m.sendOff > 0 && !m.l584OKLocked() {
		return touFirstNo
	}
	if pinned, ok := m.l641PeerLocked(); !pinned || !ok {
		return touFirstNo
	}
	return touFirstYes
}

// touFirstMarkLocked (openLight, under m.mu): avoid with the mark if the exit
// may not know the connection. Not only after a carrier's death: b449's dark
// open comes 1 s into a cut, before the death is known (1.5 to 2 s). With no
// UDP carrier in use nothing changes.
func (m *mConn) touFirstMarkLocked(avoid []any) []any {
	if !touKick || !touRetry || touStat.udp.Load() == 0 && touStat.fall.Load() == 0 || m.mode != planeLight || m.ended || m.closing {
		return avoid
	}
	if _, ok := takeHedgeMark(avoid); ok || m.touFirstLocked() != touFirstYes {
		return avoid
	}
	touStat.first.Add(1)
	m.l584At, m.l584Lo = time.Now(), 0
	m.tr.ev("tou: nothing received, the exit may not know the conn: the join goes as first-or-join")
	return append(avoid[:len(avoid):len(avoid)], touFirstMark{})
}
