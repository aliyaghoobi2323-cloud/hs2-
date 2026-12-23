package engine

import (
	"fmt"
	"log"
	"sync/atomic"
	"time"
)

// l577 HS2_L577_TOMBRECHECK (Kharej only, no wire change, default on, =0 off).
//
// serveMConnSub looks at l502's tombstones once, when a creating sub comes,
// and registers the connection later: after the route, the new mConn and, for
// a hedge sub, the hedge8 wait. When the other sub's connection was made,
// answered and removed in between, reserve found the id free and the request
// went to the destination a second time (lab l573: 3 of 172k connections, all
// probes with a late hedge). The hedge8 wait itself is safe: a sub waiting in
// join is handed the connection even if it ended meanwhile. The holes are
// before join takes its place and after its timer, so the look must be made
// under the lock that registers.
//
// With the key reserve looks again under the shard's lock. It refuses only an
// id whose connection carried bytes or was closed by its owner. One that died
// without a byte either way (its only sub's link died) repeats nothing, and
// the late sub, which has the request, may still save the user.
var l577On atomic.Bool

var l577Stat struct{ refused, bare atomic.Uint64 }

// l577Hook: tests end a connection between the look and the reserve.
var l577Hook atomic.Pointer[func(id uint64)]

// l577LogPart: with zeros too (l577Refuse's own line comes only at a refusal).
func l577LogPart() string {
	return fmt.Sprintf(" · l577 tombrecheck %v refused %d bare %d", l577On.Load(), l577Stat.refused.Load(), l577Stat.bare.Load())
}

func init() { l577On.Store(envBoolDefault("HS2_L577_TOMBRECHECK", true)) }

// l577Used (mconnTable.remove, before the shard's lock): m carried bytes
// either way, or was closed on purpose (not by losing its subs).
func (m *mConn) l577Used() bool {
	if !l577On.Load() || !l502TombKeep() {
		return true
	}
	m.mu.Lock()
	used := m.closing && !m.ended || m.ended && m.err == errMConnClosed ||
		m.sendOff > 0 || m.rawRecvd.Load() > 0 || m.rawSent.Load() > 0
	m.mu.Unlock()
	if !used {
		m.r.mu.Lock()
		used = m.r.next > 0
		m.r.mu.Unlock()
	}
	return used
}

// l577Reserve is reserve for a creating sub; ended: id's connection ended
// since l502TombRefuse, and nothing was registered.
func (t *mconnTable) l577Reserve(id uint64, mc *mConn) (ok, ended bool) {
	sh := t.shard(id)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if s := sh.m[id]; (s == nil || s.mc == nil) && l577On.Load() && l502TombOn.Load() {
		now := time.Now()
		if sh.tomb.used(id, now) {
			return false, true
		}
		if sh.tomb.has(id, now) {
			l577Stat.bare.Add(1)
		}
	}
	return sh.reserveLocked(id, mc), false
}

// l577Refuse ends a creating sub refused by l577Reserve. A first or hedge sub
// lost a race of a millisecond: the reply is on its way to Iran on the other
// sub, and an RST record could overtake and cut it, so the sub is only
// closed. The other roles get what l502TombRefuse gives them.
func l577Refuse(id uint64, role byte, w interface {
	Write([]byte) (int, error)
	SetWriteDeadline(time.Time) error
	Close() error
}) {
	n := l577Stat.refused.Add(1)
	if n&(n-1) == 0 || n%256 == 0 { // 1, 2, 4, ... then each 256th
		log.Printf("l577 tombrecheck: late creating subs refused at reserve=%d (role %d), let through after a bare end=%d", n, role, l577Stat.bare.Load())
	}
	rtrace("%x exit l577: conn ended before the reserve, sub role %d refused", id, role)
	if role != mconnRoleFirst && role != mconnRoleHedge {
		w.SetWriteDeadline(time.Now().Add(kindTimeout))
		w.Write([]byte{mRecRst})
	}
	w.Close()
}
