package engine

import (
	"slices"
	"sync/atomic"
)

// l539 HS2_L539_SKIPFAST (default on since rc15p11; "=0" off; Iran only, no wire
// change): pickSkip (l480 FIRSTPICK, l499 WAITSKIP, b449h OPENSKIP) places
// under the pool's READ lock with the fast path's compare-and-swap, as
// pickHeldFast / pickPlaneFast do (lm_fastpick.go).
//
// Why (l536 lab1, 4000 light conns closed at once and reopened within 1 s,
// like the hourly kharej xray restart): 93 % of Iran's mutex wait was
// LinkManager.mu taken for WRITING in pickSkip, called by l480FirstPick for
// nearly every new connection's first sub after the storm. HS2_L536_AVOIDSET
// made each such pick cheap, but they still ran one at a time, each holder
// stalling every fast picker (RLock) behind it.
//
// How: the very same scan (pickLockedSkipFP: steer draw, tiers, skip) runs
// under RLock; the placement is counted in the link's fpPicks only if it is
// still the value the scan ranked the link with (placeFast), else the scan
// runs again; after fastPickTries lost races the old write-locked path
// decides. pickSkip ignores the refill hold (limit 0) on both paths, so the
// hold needs no fallback here. Taken only with HS2_LM_FASTPICK on (the fast
// path's fpPicks bookkeeping); key off or FASTPICK off: the old path exactly.
//
// Races: (1) two fast skip picks (or a skip pick and pickHeldFast /
// pickPlaneFast) choose the same link: one CAS wins, the other rescans with
// the moved count — the order a serial pick would have seen. (2) A release
// (users-1) during the scan: lock-free on both paths before as well. (3)
// sampleHealth / fold / link add-remove: they take the write lock, so they
// cannot run during the scan. (4) The skip list (l480SilentLinks) was always
// built under its own RLock before the pick; unchanged.
//
// Also (same key): l480SilentLinks checks skip with skipIndex instead of
// slices.Contains (O(links) instead of O(links × skip)).
var l539SkipFast atomic.Bool

func init() { l539SkipFast.Store(envBoolDefault("HS2_L539_SKIPFAST", true)) }

var l539Stat struct {
	fast, retry, fallback atomic.Uint64
}

// pickSkipFast is pickSkip under the read lock. done=false: the caller takes
// the write-locked path (races lost).
func (m *LinkManager) pickSkipFast(skip []Link) (l Link, release func(), ok, done bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for try := 0; try < fastPickTries; try++ {
		ml, fp := m.pickLockedSkipFP(0, skip)
		if ml == nil {
			return nil, nil, false, true // no link at all, as pickSkip
		}
		if m.placeFast(ml, fp) {
			l539Stat.fast.Add(1)
			return ml.link, m.releaseFor(ml), true, true
		}
		l539Stat.retry.Add(1)
		fastPickStat.retry.Add(1)
	}
	l539Stat.fallback.Add(1)
	fastPickStat.fallback.Add(1)
	return nil, nil, false, false
}

// l539SkipIdx is slices.Contains(skip, l), indexed when the key is on.
func l539SkipIdx(skip []Link) func(Link) bool {
	if !l539SkipFast.Load() {
		return func(l Link) bool { return slices.Contains(skip, l) }
	}
	x := newSkipIndex(skip)
	return x.has
}
