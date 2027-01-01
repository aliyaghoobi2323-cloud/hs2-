package engine

import "time"

// l78 HS2_L78_HALFBORN (default on, =0 off; only with HS2_ZDU=1; no wire
// change): a link that is half-born on a bad path does not hold a hand-off.
//
// The fault (production 2027-01-01): three of nine paths lost 30-100 %. Links
// on them come up in TCP, their kindInfo is lost, and new ones replace them
// all the time: every sample of the peer check was ZDU-NO (links=93 zdu=90)
// and the upgrade never started.
//
// The check wants every live link's own announcement because a peer without
// ZDU has no generation pin (zdu_peercheck.go). A half-born link says nothing
// about that; the peer's other links do. It is left out only when all hold:
//   - it has no answer at all. An answer without ZDU, or a refused exchange,
//     is a peer without ZDU and still refuses;
//   - it is older than l78After (l78CutAfter on a cut path), so a healthy link
//     whose kindInfo is on its way is waited for as before;
//   - its path is cut by the balancer, or nothing was read from it for
//     l78After. An edge too old to open kindInfo at all also leaves no answer,
//     but its links on good paths talk (a control ping every 3 s): refused;
//   - it carries no user (Kharej: never did);
//   - at least as many links of the same pool did announce ZDU.
//
// No user can cross generations over it. Iran hand-off: the link ends in one
// old Iran process and its conns live there. Kharej hand-off: a ZDU Iran puts
// an mconn sub only on a link of the pinned instance, and a link without an
// answer has none (zduPinAvoids); should it come alive later, its answer names
// the old instance and it is a normal old link. What the pin does not cover is
// a plain one-stream conn or a UDP flow: it would work, but start on a process
// that is leaving. So the draining exit closes such links (ZDUCloseHalfBorn);
// their slots do not dial again (retireIfOver).
var l78On = envBoolDefault("HS2_L78_HALFBORN", true)

// l78After: over infoTimeout (the first exchange is lost by then) and two
// control periods (a healthy idle link is read from in every one).
const l78After = 7 * time.Second

// l78CutAfter: the same on a cut path, a round trip and a resend or two. Short,
// because links there end and come up again all the time: at 7 s one of them
// would be too young in most samples.
const l78CutAfter = 2 * time.Second

// l78HalfBorn: the link of meter m, up since born (ctrlNow), is half-born on
// a bad path. cut: the balancer has cut its path. Users are the caller's.
func l78HalfBorn(m *linkMeter, born, now int64, cut bool) bool {
	if !l78On || m == nil || m.peerInfo.Load() != nil || m.infoRefused.Load() {
		return false
	}
	if cut {
		return now-born >= int64(l78CutAfter)
	}
	if now-born < int64(l78After) || !rescueOn.Load() { // lastRd is not kept: silence unknown
		return false
	}
	rd := m.lastRd.Load()
	if rd == 0 {
		rd = born
	}
	return now-rd >= int64(l78After)
}

// l78Exit: the same for a link of the exit, with its users. cut: l78CutMeters.
func l78Exit(m *linkMeter, now int64, cut map[*linkMeter]bool) bool {
	born := m.l78Born.Load()
	return born != 0 && m.users.Load() == 0 && m.usersZeroAt.Load() == 0 && l78HalfBorn(m, born, now, cut[m])
}

// l78Excused: how many of half half-born links a pool with zdu proven ones may
// leave out: all, or none when they are the majority.
func l78Excused(half, zdu int) int {
	if half > zdu {
		return 0
	}
	return half
}

// l78CutMeters: the meters of the links this side dialed on paths its
// balancers have cut or cooled. Takes LB.mu: not under linkPeers.mu.
func l78CutMeters() map[*linkMeter]bool {
	if !l78On {
		return nil
	}
	lbSeedReg.mu.Lock()
	lbs := append([]*LB(nil), lbSeedReg.lbs...)
	lbSeedReg.mu.Unlock()
	out := map[*linkMeter]bool{}
	for _, b := range lbs {
		b.mu.Lock()
		now := b.now()
		for k, i := range b.held {
			m := b.hooks[k].mtr
			if m == nil || i >= len(b.paths) {
				continue
			}
			cut := i < len(b.until) && b.until[i].After(now)
			if b.auto2On() && b.judge != nil {
				q := b.judge.p[b.paths[i].Name()]
				cut = cut || q != nil && q.cut
			}
			if cut {
				out[m] = true
			}
		}
		b.mu.Unlock()
	}
	return out
}

// ZDUCloseHalfBorn closes the half-born links of a draining exit (every drain
// tick) and returns how many. One with recent TUN traffic stays.
func ZDUCloseHalfBorn() int {
	p := zduExitPeers.Load()
	if !l78On || p == nil || !zduOn.Load() || !zduDraining.Load() {
		return 0
	}
	cut, now := l78CutMeters(), ctrlNow()
	var cs []func() error
	p.mu.Lock()
	for m := range p.m {
		if m.tcp != nil && l78Exit(m, now, cut) && !zduL3Busy(m, now) {
			cs = append(cs, m.tcp.Close)
		}
	}
	p.mu.Unlock()
	for _, c := range cs {
		c()
	}
	return len(cs)
}
