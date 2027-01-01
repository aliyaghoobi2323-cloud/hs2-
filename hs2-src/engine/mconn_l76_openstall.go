package engine

import (
	"fmt"
	"sync/atomic"
)

// l76 HS2_L76_OPENSTALL (default on, =0 off; Iran only, no wire change).
//
// HS2_L627_FIRSTWAIT takes a new connection's first open off a link gone
// silent, but only a records one. While the duplication budget is capped (any
// real cut: every live connection asks for copies) the first sub is raw, and
// its OpenStream waited for the writer of the dark link with no limit but the
// link's own death. No mConn exists before that open returns, so no rescue
// (l573, l501, l502, er91) ever saw the user. Lab tou61 NA2, 4 of 8 Iran IPs
// cut: 18 users waited 16 to 18 s, all in the open (l532: open max 18210 ms,
// request max 204 ms); every other run with that cut, rc15p35 too, had opens
// of about 20 s.
//
// With the key the raw first open goes the same way (l576OpenTry): after
// max(300 ms, 3 srtt) of silence it is given up at its SYN and done again on
// a link that reads and whose writes were acked since (l627AckDst), at most
// l576Moves times under l576Take's rate. The header is written only after the
// SYN got through and never after giveUp, so the exit never hears of a
// given-up open and the destination is dialled once. With no such link (every
// path dark) nothing is opened and the open waits as before.
// A first open already in its header write is not given up (as in l627).
var l76On atomic.Bool

func init() { l76On.Store(envBoolDefault("HS2_L76_OPENSTALL", true)) }

var l76Stat struct {
	raw   atomic.Uint64 // raw first opens that went through l576OpenTry
	moved atomic.Uint64 // of them opened on another link than the picked one
}

func l76LogPart() string {
	return fmt.Sprintf(" | l76 openstall %v raw %d moved %d", l76On.Load(), l76Stat.raw.Load(), l76Stat.moved.Load())
}

// l76Role is asked for the first sub's role once its stream is there.
type l76Role func(Link, stream) (role byte, h6 bool)

// l76Hdr: the role of the first open picked on l (raw: its exit takes a raw
// first sub). A link it moved to answers for itself: another exit generation
// may not read raw.
func (e *mconnEdge) l76Hdr(l Link, raw bool) l76Role {
	if !raw || !l76On.Load() {
		return nil
	}
	return func(to Link, st stream) (byte, bool) {
		ok := to == l
		if mtr := linkMeterOf(to); !ok && mtr != nil {
			ok = mtr.peerInfo.Load().mconnRaw()
		}
		return e.l82FirstRole(ok, to, st) // HS2_L82_OPENSHARE (l82_openshare.go)
	}
}

// firstRole: the role of a connection's first sub on l; h6: its request gets a
// copy (b469n HS2_LITE_H6, which needs a raw first sub).
func firstRole(raw bool, l Link, st stream) (role byte, h6 bool) {
	h6 = raw && rawCapable(st) && h6PeerOK(l)
	if !raw || !rawCapable(st) || hedgeWantRecords() && hedgeLinkOK(l) && !h6 { // HS2_LITE_HEDGE2: a hedged conn needs records (mconn_b455_hedge.go)
		return mconnRoleFirst, h6
	}
	if rescueOn.Load() && rescuePeerOK(l) {
		return mconnRoleFirstRawRescue, h6 // HS2_MCONN_RESCUE (mconn_rescue.go)
	}
	return mconnRoleFirstRaw, h6
}

// setFirstRole marks the sub with the role its header carried.
func (s *mconnSub) setFirstRole(role byte, h6 bool) {
	s.raw = role == mconnRoleFirstRaw || role == mconnRoleFirstRawRescue
	s.rescue = role == mconnRoleFirstRawRescue
	s.rescRec = s.rescue && rescueRecOn.Load() && rescueRecPeerOK(s.hsLink)
	s.h6 = h6 && s.raw
}

func l76Note(s *mconnSub, moved bool) {
	if !s.raw {
		return
	}
	l76Stat.raw.Add(1)
	if moved {
		l76Stat.moved.Add(1)
	}
}
