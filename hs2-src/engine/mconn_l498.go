package engine

import (
	"fmt"
	"log"
	"slices"
	"sync/atomic"
	"time"
)

// l498 DARKLIVE (HS2_L498_DARKLIVE, default on since rc15p5, =0 off; no wire change; Iran edge).
// Lab2 l498 trace (HS2_MCONN_TRACE on the call port, 1/4 links blackholed
// 5 s every 15 s): a call whose two subs both rode links of the blackholed
// group went receive-silent; b449's dark open (b449DarkOpenLocked) opened its
// third sub with only the two dark subs' links in avoid, and the pool pick
// landed on another link of the same dead group (l485 open "rdAge=1035ms
// bo=2"): cs223 then resent the dead subs' tail onto that dead sub too, and
// the call waited for the blackhole's end plus the links' TCP RTO backoff
// (backoff 4, rto ~4.6 s after a 5 s blackhole): 8..9 s. The call opens of
// cresc/stuck/late already carry LIVEPICK's mark (l485 CALLOPEN); the dark
// open did not. With the key on, b449's dark open and its no-usable-sub open
// carry both marks: l480LiveMark (only links that read within l480LiveFor,
// pool-wide; none: unchanged) and l480PendMark (leave out links silent while
// pending, or recovering from a backoff, l488Avoid; none other: unchanged).
var l498DarkLive atomic.Bool

// rc15p5: default on together with HS2_L500_PINGSIL (lb_l500_pingsil.go):
// lab2 l500 ships the pair; PINGSIL alone hurt light (probe p999 +59 ms *).
func init() { l498DarkLive.Store(envBoolDefault("HS2_L498_DARKLIVE", true)) }

var l498Stat struct {
	opens  atomic.Uint64 // b449 dark / no-usable-sub opens that joined a sub
	stale  atomic.Uint64 // ... on a link that had read nothing for l498StaleAge (measured with the key off too)
	marked atomic.Uint64 // opens that carried the l498 marks (key on)
	logAt  atomic.Int64
}

// l498StaleAge: a joined sub's link silent this long is a dark pick.
const l498StaleAge = 600 * time.Millisecond

// l498Avoid: avoid with the LIVEPICK and NEWPICK marks when the key is on.
func l498Avoid(avoid []any) []any {
	if !l498DarkLive.Load() {
		return avoid
	}
	l498Stat.marked.Add(1)
	avoid = l480WithLiveAlways(avoid)
	if !slices.ContainsFunc(avoid, func(a any) bool { _, ok := a.(l480PendMark); return ok }) {
		avoid = append(avoid[:len(avoid):len(avoid)], l480PendMark{})
	}
	return avoid
}

// l498OpenLight: openLight, then the joined sub's link read age (stats).
func (m *mConn) l498OpenLight(avoid []any) {
	m.mu.Lock()
	n0 := len(m.subs)
	m.mu.Unlock()
	defer m.l663Rescue()()
	m.openLight(avoid)
	m.mu.Lock()
	var key any
	if len(m.subs) > n0 {
		key = m.subs[len(m.subs)-1].key
	}
	m.mu.Unlock()
	if key == nil {
		return
	}
	l498Stat.opens.Add(1)
	if l, ok := key.(Link); ok {
		if mtr := linkMeterOf(l); mtr != nil {
			if rd := mtr.lastRd.Load(); rd != 0 && time.Duration(ctrlNow()-rd) >= l498StaleAge {
				l498Stat.stale.Add(1)
			}
		}
	}
	l498Log()
}

func l498LogPart() string {
	return fmt.Sprintf("l498 darklive %v opens %d stale %d marked %d", l498DarkLive.Load(),
		l498Stat.opens.Load(), l498Stat.stale.Load(), l498Stat.marked.Load())
}

func l498Log() {
	now := monoNano(time.Now())
	last := l498Stat.logAt.Load()
	if last != 0 && now-last < int64(10*time.Second) || !l498Stat.logAt.CompareAndSwap(last, now) {
		return
	}
	log.Printf("mconn %s", l498LogPart())
}
