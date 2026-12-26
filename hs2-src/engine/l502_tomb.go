package engine

import (
	"log"
	"sync"
	"sync/atomic"
	"time"
)

// l502 exit tombstones (HS2_L502_TOMB, rc15p5 default on, =0 off; Kharej only, no wire
// change).
//
// Lab l502 (lab3, MCONN trace on the probe port): a light probe's first sub
// and hedge sat on blackholed links; a rescue sub (hedge role) reached the
// exit, which created the connection, served it and ended it. When the
// blackhole ended the late first/hedge subs arrived for that id: the table
// had forgotten it (remove), so a creating role (first, first-raw, hedge,
// rescue join) reserved a NEW connection, dialed the destination again and
// replayed the request (Kharej "tracing ... sent=1024" 5-9 s after the end):
// the destination saw the request twice — wrong for non-idempotent traffic.
//
// With the key, a published connection's id that the table removes is kept
// as a tombstone for l502TombFor (two rotating maps per shard: 30-60 s); a
// creating sub for a tombstoned id gets an RST record and is closed (Iran's
// conn, if still there, ends as on any exit RST). HS2_L502_TOMBCOUNT=1 keeps
// the tombstones but only counts such subs (observe-only, for A/B).

var (
	l502TombOn    atomic.Bool
	l502TombCount atomic.Bool
	l502TombFor   = 30 * time.Second // per generation; an id lives 30-60 s

	l502TombStat struct {
		kept    atomic.Uint64 // ids tombstoned
		hits    atomic.Uint64 // creating subs for a tombstoned id (refused with the key)
		hitsRJ  atomic.Uint64 // ... of them rescue joins
		refused atomic.Uint64 // ... refused (key on)
	}
)

func init() {
	l502TombOn.Store(envBoolDefault("HS2_L502_TOMB", true)) // rc15p5: default on (=0 off)
	l502TombCount.Store(envBoolDefault("HS2_L502_TOMBCOUNT", false))
}

func l502TombKeep() bool { return l502TombOn.Load() || l502TombCount.Load() }

// l502Tombs: one shard's tombstones (under the shard's lock).
type l502Tombs struct {
	cur, old        map[uint64]bool  // false: the conn ended without a byte either way (l577)
	at              time.Time        // cur's start
	clean, oldClean map[uint64]int64 // l606: when ids that answered closed cleanly (same generations)
}

func (tb *l502Tombs) rotate(now time.Time) {
	if tb.cur == nil || now.Sub(tb.at) >= l502TombFor || tb.l642Full(now) {
		if tb.cur != nil && now.Sub(tb.at) < 2*l502TombFor {
			tb.old, tb.oldClean = tb.cur, tb.clean
		} else {
			tb.old, tb.oldClean = nil, nil
		}
		tb.cur, tb.clean, tb.at = map[uint64]bool{}, map[uint64]int64{}, now
	}
}

func (tb *l502Tombs) add(id uint64, now time.Time, used bool) {
	tb.rotate(now)
	tb.cur[id] = used
}

func (tb *l502Tombs) has(id uint64, now time.Time) bool {
	if tb.cur == nil {
		return false
	}
	tb.rotate(now)
	if _, ok := tb.cur[id]; ok {
		return true
	}
	_, ok := tb.old[id]
	return ok
}

// used (l577): has, and bytes went to or came from its destination.
func (tb *l502Tombs) used(id uint64, now time.Time) bool {
	return tb.has(id, now) && (tb.cur[id] || tb.old[id])
}

// tombed: id ended here within the tombstone window.
func (t *mconnTable) tombed(id uint64) bool {
	if !l502TombKeep() {
		return false
	}
	sh := t.shard(id)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	return sh.tomb.has(id, time.Now())
}

// l502TombRefuse (serveMConnSub, creating roles): true when the sub was
// refused (RST + close) for a tombstoned id.
func l502TombRefuse(tbl *mconnTable, id uint64, role byte, w interface {
	Write([]byte) (int, error)
	SetWriteDeadline(time.Time) error
	Close() error
}) bool {
	if !tbl.tombed(id) {
		return false
	}
	l502TombStat.hits.Add(1)
	if role == mconnRoleRescueJoin {
		l502TombStat.hitsRJ.Add(1)
	}
	l502TombLogStart()
	rtrace("%x exit l502 tomb: late sub role %d for an ended conn", id, role)
	if !l502TombOn.Load() {
		return false
	}
	if role == mconnRoleFirst || role == mconnRoleHedge { // HS2_L606_LATESUB (mconn_l606_latesub.go)
		switch tbl.l606Look(id, l606QuietFor) {
		case l606Again:
			l606Stat.again.Add(1)
			return false
		case l606Quiet:
			l606Stat.quiet.Add(1)
			l502TombStat.refused.Add(1)
			w.Close()
			return true
		}
	}
	l502TombStat.refused.Add(1)
	w.SetWriteDeadline(time.Now().Add(kindTimeout))
	w.Write([]byte{mRecRst})
	w.Close()
	return true
}

var l502TombLogOnce sync.Once

func l502TombLogStart() {
	l502TombLogOnce.Do(func() {
		go func() {
			var last [5]uint64
			for range time.Tick(30 * time.Second) {
				c := [5]uint64{l502TombStat.kept.Load(), l502TombStat.hits.Load(), l502TombStat.hitsRJ.Load(), l502TombStat.refused.Load(), l650Stat.moves.Load()}
				if c != last {
					last = c
					log.Printf("l502 tomb (HS2_L502_TOMB=%v): kept=%d late-creating-subs=%d (rescue-join %d) refused=%d%s",
						l502TombOn.Load(), c[0], c[1], c[2], c[3], l650LogPart())
				}
			}
		}()
	})
}
