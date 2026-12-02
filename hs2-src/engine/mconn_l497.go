package engine

import (
	"fmt"
	"log"
	"sync/atomic"
	"time"
)

// l497 HS2_L497_FRESHPICK (default off, lab A/B; Iran side, no wire change).
//
// lab2 l491c cl6B (call 5328491706119399550, ordinary fault: 1/4 links
// blackholed 5 s every 15 s): both subs of the call sat in the blackholed
// group; b449's call rescue (openLight -> pickPlaneCall, cresc:
// pickCallRescueLocked -> cs286ApartLocked [-> l491ApartLocked]) opened the
// fresh sub on another link of that same blackholed group. cs223 queued
// ~47 KB on it and the call stalled ~5 s, to the end of the event. Neither
// pick looks at the link's own receive: pickCallRescueLocked only keeps off
// the lowered (rescueLow) paths, and the cs286/l491 re-pick tiers only see
// draining/retiring/suspect/degraded/cooled. A per-link blackhole is none of
// these for its first seconds (b399 marks whole paths only).
//
// FRESHPICK: every call rescue pick (cresc, stuck, move, rs145) and its
// cs286/l491 re-pick first take only links whose receive is fresh:
//   - read with bytes within HS2_L497_FRESH_MS (default 400 ms), or
//   - nothing written unanswered for >= that age and a read within
//     HS2_L497_IDLE_MS (default 3500 ms: one control ping period + margin;
//     an idle healthy link reads a pong every 3 s),
//   - and its path not b399-stalled.
//
// When no fresh link qualifies the pick is unchanged (today's behaviour).
// A re-pick (cs286/l491 apart) that finds no fresh link apart keeps the
// first pick when that one is fresh: a live shared path beats a dead apart
// one.
var l497On atomic.Bool
var l497FreshNs, l497IdleNs atomic.Int64

func init() {
	l497On.Store(envBoolDefault("HS2_L497_FRESHPICK", false))
	l497FreshNs.Store(int64(envMsDefault("HS2_L497_FRESH_MS", 400*time.Millisecond)))
	l497IdleNs.Store(int64(envMsDefault("HS2_L497_IDLE_MS", 3500*time.Millisecond)))
}

var l497Stat struct {
	picks   atomic.Uint64 // call rescue picks seen (cresc/stuck/move/rs145), key on or off
	stale   atomic.Uint64 // ... whose final link was not fresh (measured with the key off too)
	staleMs atomic.Uint64 // sum of the stale links' read age, ms
	fresh   atomic.Uint64 // key on: pick taken among fresh links
	fall    atomic.Uint64 // key on: no fresh link, today's pick
	keep    atomic.Uint64 // key on: apart re-pick found no fresh link apart, kept the fresh first pick
}

func l497LogPart() string {
	return fmt.Sprintf(" · l497 on %v picks %d stale %d staleMs %d fresh %d fall %d keep %d", l497On.Load(),
		l497Stat.picks.Load(), l497Stat.stale.Load(), l497Stat.staleMs.Load(), l497Stat.fresh.Load(), l497Stat.fall.Load(), l497Stat.keep.Load())
}

// l497NowHook: tests replace ctrlNow.
var l497NowHook atomic.Pointer[func() int64]

func l497Now() int64 {
	if h := l497NowHook.Load(); h != nil {
		return (*h)()
	}
	return ctrlNow()
}

// l497FreshAt: the link's receive is fresh at nowc (see above). A link with
// no meter is never fresh (unknown).
func l497FreshAt(ml *managedLink, nowc int64) bool {
	if ml == nil || ml.mtr == nil || b399Stalled(ml) {
		return false
	}
	rd := ml.mtr.lastRd.Load()
	if rd == 0 {
		return false
	}
	age := time.Duration(nowc - rd)
	fresh := time.Duration(l497FreshNs.Load())
	if age <= fresh {
		return true
	}
	if age > time.Duration(l497IdleNs.Load()) {
		return false
	}
	wr := ml.mtr.lastWr.Load()
	if wr > rd && time.Duration(nowc-ml.mtr.pendSince.Load()) >= fresh {
		return false // bytes written and unanswered for the fresh age
	}
	return true
}

// l497Note (m.mu held): count one final call rescue pick.
func l497Note(ml *managedLink) {
	if ml == nil {
		return
	}
	l497Stat.picks.Add(1)
	if ml.mtr == nil {
		return
	}
	nowc := l497Now()
	rd, wr, ps := ml.mtr.lastRd.Load(), ml.mtr.lastWr.Load(), ml.mtr.pendSince.Load()
	fresh := l497FreshAt(ml, nowc)
	if !fresh {
		l497Stat.stale.Add(1)
		if rd != 0 {
			l497Stat.staleMs.Add(uint64(time.Duration(nowc-rd) / time.Millisecond))
		}
	}
	if l497Trace.Load() {
		pend := int64(-1)
		if wr > rd {
			pend = int64(time.Duration(nowc-ps) / time.Millisecond)
		}
		log.Printf("l497 pick link %d path %s fresh %v rdAgeMs %d pendMs %d stall %v on %v", ml.id, ml.mtr.path, fresh,
			int64(time.Duration(nowc-rd)/time.Millisecond), pend, b399Stalled(ml), l497On.Load())
	}
}

// HS2_L497_TRACE (default off): one log line per call rescue pick.
var l497Trace atomic.Bool

func init() { l497Trace.Store(envBoolDefault("HS2_L497_TRACE", false)) }

// pickCallRescueFreshLocked (m.mu held): pickCallRescueLocked, first among
// fresh links only (key on), then today's pick.
func (m *LinkManager) pickCallRescueFreshLocked(avoid []any, pool *peerInfo, also func(*managedLink) bool) *managedLink {
	if l497On.Load() {
		nowc := l497Now()
		if ml := m.pickCallRescueLocked(avoid, pool, func(ml *managedLink) bool {
			return l497FreshAt(ml, nowc) && (also == nil || also(ml))
		}); ml != nil {
			l497Stat.fresh.Add(1)
			return ml
		}
		l497Stat.fall.Add(1)
	}
	return m.pickCallRescueLocked(avoid, pool, also)
}

// l497ApartLocked (m.mu held): cs286ApartLocked for a call rescue pick. Key
// on and ml fresh: the apart re-pick takes only fresh links; with none apart
// the fresh ml stays.
func (m *LinkManager) l497ApartLocked(p mPlane, avoid []any, pool *peerInfo, ml *managedLink) *managedLink {
	if !l497On.Load() || ml == nil || !l497FreshAt(ml, l497Now()) {
		return m.cs286ApartLocked(p, avoid, pool, ml)
	}
	m.l497Want = true
	out := m.cs286ApartLocked(p, avoid, pool, ml)
	m.l497Want = false
	if out == nil || !l497FreshAt(out, l497Now()) {
		l497Stat.keep.Add(1)
		return ml
	}
	return out
}

// l497PickOK (m.mu held): the extra re-pick filter while l497ApartLocked runs.
func (m *LinkManager) l497PickOK(c *managedLink, nowc int64) bool {
	return !m.l497Want || l497FreshAt(c, nowc)
}
