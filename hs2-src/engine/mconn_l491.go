package engine

import (
	"fmt"
	"slices"
	"sync/atomic"
	"time"
)

// l491 HS2_L491 (default off, lab A/B; Iran side, no wire change).
//
// Prod 2026-12-01: 37 of 43 "every sub died" on the Iran edge came while
// ALL paths of ONE Iran IP were cut (up to 124 s) and the other Iran IPs
// were healthy. lab/l491 (lab2 netns, 3 Iran IPs x 2 Kharej IPs, one Iran
// IP blackholed 35 s): a lite conn's hedge sub lands on the first sub's
// Iran IP (often its very path: the hedge pick only avoids the first link),
// and cs286's call rule keeps copies apart by path (Iran IP > Kharej IP), so
// a call's two subs can share an Iran IP through the two Kharej IPs. One IP
// cut then darkens every sub of the conn at once.
//
// APART: the placement of a lite conn's hedge sub and of every call sub
// (cs286) first looks for a link on an Iran IP none of the conn's other live
// subs ride (the cs286 tiers: light, then not lowered/cooled, ...); when no
// other Iran IP has a usable link the pick stays. The Kharej side keeps no
// path on its links (mtr.path is empty there): nothing changes there.
var l491On atomic.Bool

// Parts (rc15p4: KEEP and HEDGE default on, CALL defaults to HS2_L491 = off): HS2_L491_KEEP (KEEPPROOF), HS2_L491_HEDGE
// (APART for the hedge sub), HS2_L491_CALL (APART for call subs after cs286).
var l491Keep, l491HedgeApart, l491CallApart atomic.Bool

func init() {
	l491On.Store(envBoolDefault("HS2_L491", false))
	// rc15p4: KEEP and HEDGE default on (lab2 l491: IP-outage crowd BROKE
	// -100 %, same-IP hedge 31 % -> 0..2 %); HS2_L491=0 or the part's own
	// key =0 turns each off. CALL stays = HS2_L491 (off) until its own A/B.
	l491Keep.Store(envBoolDefault("HS2_L491_KEEP", envBoolDefault("HS2_L491", true)))
	l491HedgeApart.Store(envBoolDefault("HS2_L491_HEDGE", envBoolDefault("HS2_L491", true)))
	l491CallApart.Store(envBoolDefault("HS2_L491_CALL", l491On.Load()))
}

var l491Stat struct {
	marks  atomic.Uint64 // hedge opens given the mark
	branch atomic.Uint64 // pickPlaneCallOne took the mark (no call mark)
	first  atomic.Uint64 // l491FirstApart saw the mark (pickFirstLite)
	fsame  atomic.Uint64 // ... and the pick shared an avoided Iran IP
	kept   atomic.Uint64 // pick already on an Iran IP no other sub rides
	moved  atomic.Uint64 // re-picked onto another Iran IP
	nocand atomic.Uint64 // shared an Iran IP, no other IP had a link
}

func l491LogPart() string {
	return fmt.Sprintf(" · l491 keep %v hedge %v call %v marks %d branch %d first %d fsame %d kept %d moved %d nocand %d keepheld %d", l491Keep.Load(), l491HedgeApart.Load(), l491CallApart.Load(), l491Stat.marks.Load(), l491Stat.branch.Load(), l491Stat.first.Load(), l491Stat.fsame.Load(),
		l491Stat.kept.Load(), l491Stat.moved.Load(), l491Stat.nocand.Load(), l491Stat2.held.Load())
}

// l491ApartMark in an avoid list (the hedge open): place the sub on another
// Iran IP than the avoided live links.
// k is the first sub's link (as avoidKey): the hosts come from it, not
// from the whole avoid list (l480 NEWPICK adds every silent-pending pool
// link to it, on every Iran IP: the first lab run found no other IP).
type l491ApartMark struct{ k any }

func takeL491ApartMark(avoid []any) ([]any, []any, bool) {
	for i, a := range avoid {
		if mk, ok := a.(l491ApartMark); ok {
			return append(avoid[:i:i], avoid[i+1:]...), []any{mk.k}, true
		}
	}
	return avoid, nil, false
}

// l491HostsLocked (m.mu held): the Iran IPs the alive avoided links ride.
func (m *LinkManager) l491HostsLocked(avoid []any) map[string]bool {
	var hosts map[string]bool
	for _, ml := range m.links {
		path := mlPath(ml)
		if path == "" || !ml.link.Alive() || !avoided(ml.link, avoid) {
			continue
		}
		if hosts == nil {
			hosts = map[string]bool{}
		}
		hosts[pathHost(path)] = true
	}
	return hosts
}

// l491ApartLocked (m.mu held): ml, or a re-pick on an Iran IP none of the
// avoided live links ride.
func (m *LinkManager) l491ApartLocked(p mPlane, avoid, from []any, pool *peerInfo, ml *managedLink) *managedLink {
	if ml == nil {
		return ml
	}
	path := mlPath(ml)
	if path == "" {
		return ml
	}
	hosts := m.l491HostsLocked(from)
	if hosts == nil || !hosts[pathHost(path)] {
		l491Stat.kept.Add(1)
		return ml
	}
	if c := m.cs286PickLocked(p, avoid, pool, func(path string) bool { return !hosts[pathHost(path)] }); c != nil {
		l491Stat.moved.Add(1)
		return c
	}
	l491Stat.nocand.Add(1)
	return ml
}

// l491HedgeAvoid (Iran, hedgeStartLocked): the mark on the hedge open.
func l491HedgeAvoid(avoid []any, first any) []any {
	if !l491HedgeApart.Load() {
		return avoid
	}
	l491Stat.marks.Add(1)
	return append(avoid, l491ApartMark{k: avoidKey(first)})
}

// KEEPPROOF (same key): lab/l491 trace t2B (conn 7608844231175192393): a
// crowd message written ~0.3 s before its Iran IP went dark was dropped from
// the sub's kept chunks by the 1 s sweeper's TCP look ("no RTO loss for a
// chunk this old: TCP delivered it": the link's RTO had not fired yet). b449
// opened a live sub on another IP 0.9 s later, l477 found no tail to resend
// ("seq 0 sent 0"), the exit waited for the bytes until the dead subs died
// ("missing bytes never arrived") and the user's request timed out. Now the
// look keeps the chunks while the link still has unacked bytes and read
// nothing for the keep age: on a live link reads go on and the trim runs as
// before.
var l491Stat2 struct {
	held atomic.Uint64 // sweeper trims held: unacked on a silent link
}

// l491SilentHook: tests replace the link silence check.
var l491SilentHook atomic.Pointer[func(*msub, time.Duration) bool]

func l491KeepSilent(x *msub, la linkAck, age time.Duration) bool {
	if !l491Keep.Load() || la.unacked == 0 {
		return false
	}
	if h := l491SilentHook.Load(); h != nil {
		if (*h)(x, age) {
			l491Stat2.held.Add(1)
			return true
		}
		return false
	}
	mtr := dcMeterOf(x)
	if mtr == nil {
		return false
	}
	rd := mtr.lastRd.Load()
	if rd == 0 || time.Duration(ctrlNow()-rd) <= age {
		return false
	}
	l491Stat2.held.Add(1)
	return true
}

// l491FirstApart (no locks held): a hedge open that runs before the first
// sub's open finished takes the first-sub pick (pickFirstLite: pickWait,
// which knows no avoid list; t2B: s0 and the hedge s1 on one path). With
// the APART mark and l on an avoided live link's Iran IP, a re-pick through
// pickPlaneCall (the mark's placement); moved=false keeps l.
func (m *LinkManager) l491FirstApart(p mPlane, avoid []any, l Link) (Link, func(), bool) {
	if !l491HedgeApart.Load() || p != planeLight {
		return nil, nil, false
	}
	_, from, ok := takeL491ApartMark(slices.Clone(avoid))
	if !ok {
		return nil, nil, false
	}
	l491Stat.first.Add(1)
	m.mu.Lock()
	hosts := m.l491HostsLocked(from)
	same := false
	for _, ml := range m.links {
		if ml.link == l {
			same = hosts[pathHost(mlPath(ml))] && mlPath(ml) != ""
			break
		}
	}
	m.mu.Unlock()
	if !same {
		return nil, nil, false
	}
	l491Stat.fsame.Add(1)
	l2, rel2, ok := m.pickPlaneCall(p, avoid)
	if !ok {
		return nil, nil, false
	}
	if l2 == l {
		rel2()
		return nil, nil, false
	}
	return l2, rel2, true
}
