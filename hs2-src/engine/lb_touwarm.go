package engine

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"time"
)

// A path whose links run inside the UDP carrier (lb_tou.go) loses all of them
// at once when UDP dies, and with a single path there is nowhere else to go.
//
// HS2_TOU_WARM (links, default 3, 0 off; lab2 with 40 users and TCP 25 % loss:
// the longest gap's median 2.0 s against 2.9 s without, and far fewer over 3 s;
// nothing for new connections): while a path is on UDP that many of
// its links stay on plain TCP. Iran marks them warm: a new connection's first
// sub goes there last (as to a cut path's link), no download is striped onto
// them, but for the second copy of a light connection they count as another
// path when no other real path is healthy. Kharej dials and keeps them
// (cmd/hs2/lb_tou.go).
//
// HS2_TOU_KICK (default on): on Iran the links of a dead carrier are marked at
// once, not at the next pool tick, and connections with nothing but such links
// open a sub on a live one right away.
//
// HS2_TOU_RETRY (default on): where the moved connections go is a lossy TCP
// path, too. Lab2 (one Reality path, TCP 25 % loss, trace of both ends): the
// one new sub went on a TCP link whose lost packet was in RTO backoff 4 and
// stood 5.3 s, then 3.5 s again; the ordinary dark open refuses a fourth sub
// while the dead carrier's three count, so nothing else was tried for 8.7 s.
// And a rescued raw connection has one sub, with 20 to 37 others on the same
// link; a link standing on Kharej's side (its acks come, its data does not)
// held them up to 21 s, some of it after UDP was back.
// Now, for touFallFor after a death, on the plain links of that path: those in
// an RTO are marked (touSlow) and picked last, and a connection whose every sub
// waits for an answer on a link that stands or was silent for touSilent opens one more
// elsewhere (touRetryMax at most); the joining sub is given the unproven chunks
// at once. The open never goes on another link of the dead carrier: with no
// plain link up yet it did, and five dead subs shut the rule off (lab2 without
// warm links: 10 of 28 cuts, up to all 40 users, 12 to 17 s).
// Raw connections there are rescued as off a dead link (touMute).
//
// With no path on UDP the loop below only looks at the links' udp flags.

var (
	touWarmN = min(max(0, envIntDef("HS2_TOU_WARM", 3)), 16)
	touKick  = os.Getenv("HS2_TOU_KICK") != "0"
	touRetry = os.Getenv("HS2_TOU_RETRY") != "0"
)

const (
	touLoopT   = 100 * time.Millisecond
	touKickFor = 10 * time.Second // connections are looked at this long after a death
	// a new sub that heard nothing for this long, on a link that stands, is not waited for
	touRetryAfter = 300 * time.Millisecond
	touRetryMax   = 3 // subs outside the dead carrier, the first one included
	touDeadMax    = 8 // dead-carrier subs a connection may have and still open one elsewhere
	touSilent     = time.Second
	touQueue      = 16 << 10
	touFallFor    = time.Minute
	touFallT      = 500 * time.Millisecond // the look at the connections after touKickFor
)

var touStat struct {
	deaths, dup, kicked, wait, held, again, rejoin, first, noFirst atomic.Uint64
	warm, dead, slow, fall, udp                                    atomic.Int64 // now
}

func touLogPart() string {
	s := &touStat
	return fmt.Sprintf("warm links %d, second copies on them %d, dead-carrier links %d, carrier deaths %d, connections moved %d (again %d, waited for a link %d, rescue retries kept %d), standing plain links %d, raw upgrades held %d, opened as first-or-join %d (not possible %d)",
		s.warm.Load(), s.dup.Load(), s.dead.Load(), s.deaths.Load(), s.kicked.Load(), s.again.Load(), s.wait.Load(), s.rejoin.Load(), s.slow.Load(), s.held.Load(), s.first.Load(), s.noFirst.Load()) + touLastPart() + touMovePart()
}

// TouWarm is how many links of an n-link path on UDP stay on plain TCP: a
// quarter at most.
func TouWarm(n int) int { return min(touWarmN, (n+2)/4) }

// touSlowMark (after touMark, without m.mu held): while a carrier is dead, the
// plain links that stand in a retransmission timeout.
func (m *LinkManager) touSlowMark() {
	if !touRetry || !touKick || len(m.touDied) == 0 && touStat.fall.Load() == 0 {
		return
	}
	now := time.Now()
	for p, t := range m.touDied {
		if now.Sub(t) > touFallFor {
			delete(m.touDied, p)
		}
	}
	m.mu.RLock()
	ls := make([]*managedLink, 0, len(m.links))
	for _, ml := range m.links {
		if ml.mtr != nil && !ml.mtr.udp && ml.link != nil {
			ls = append(ls, ml)
		}
	}
	m.mu.RUnlock()
	var n, fall int64
	changed := false
	for _, ml := range ls {
		on := !m.touDied[ml.mtr.path].IsZero()
		if ml.mtr.touFall.Store(on); on {
			fall++
		}
		slow, late, out := false, false, false
		if on && ml.link.Alive() {
			st, ok := linkTCPStatsOf(ml.link)
			slow, late = ok && touStands(st), ok && touOverdue(st)
			out = slow && st.backoff > 1 && st.lastAck > touSilent
		}
		ml.mtr.touOut.Store(out)
		ml.mtr.touLate.Store(late)
		if slow {
			n++
		}
		if ml.mtr.touSlow.Swap(slow) != slow {
			changed = true
		}
	}
	touStat.slow.Store(n)
	touStat.fall.Store(fall)
	if changed {
		m.b327Bump()
	}
}

// touStands: a lost packet's retransmission was lost, too, or a queue waits
// behind a collapsed window (lab2: 32 KB at 1 KB/s, a new connection waited 7.8 s).
func touStands(st tcpStat) bool {
	return st.unacked > 0 && (st.backoff > 0 || st.notsent >= touQueue)
}

// touAvoid, for an open off a dead carrier (touHasLive): every link in one, and
// the marked plain links if there is an unmarked one to go to.
func (m *LinkManager) touAvoid() (out []any) {
	if !touRetry {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	other, dead := false, []any(nil)
	for _, ml := range m.links {
		if ml.mtr == nil || !ml.link.Alive() {
			continue
		}
		if ml.mtr.touDead.Load() {
			dead = append(dead, avoidKey(ml.link))
			continue
		}
		if ml.mtr.udp {
			continue
		}
		if ml.mtr.touSlow.Load() {
			out = append(out, avoidKey(ml.link))
		} else if !ml.suspect && !ml.draining {
			other = true
		}
	}
	if !other {
		return dead
	}
	return append(out, dead...)
}

func touDead(mtr *linkMeter) bool { return mtr != nil && mtr.touDead.Load() }

// touLoop (Iran) keeps the marks: ml.warm and mtr.touDead.
func (m *LinkManager) touLoop(ctx context.Context) {
	t := time.NewTicker(touLoopT)
	defer t.Stop()
	var till, looked, moved time.Time
	last, said := "", time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		now := time.Now()
		if m.touMark() {
			till = now.Add(touKickFor)
		}
		m.touLastTick()
		m.touSlowMark()
		if touKick && (now.Before(till) || touStat.fall.Load() > 0 && now.Sub(looked) >= touFallT) {
			looked = now
			touKickConns()
		}
		if touMoveOn && now.Sub(moved) >= touMoveLook {
			moved = now
			m.touLossTick()
			touMoveKick(now, m.touMoveReady.Load())
		}
		if now.Sub(said) >= 10*time.Second {
			said = now
			if s := touLogPart(); s != last && (last != "" || touStat.warm.Load()+touStat.dead.Load() > 0) {
				last = s
				m.log("lb via: %s", s)
			}
		}
	}
}

// touMark is one pass; true: a carrier died since the last one.
func (m *LinkManager) touMark() (died bool) {
	type path struct {
		n, warm   int
		udp, dead bool
	}
	m.mu.RLock()
	any := false
	for _, ml := range m.links {
		if ml.mtr != nil && (ml.mtr.udp || ml.warm) {
			any = true
			break
		}
	}
	m.mu.RUnlock()
	if !any {
		touStat.warm.Store(0)
		touStat.dead.Store(0)
		touStat.udp.Store(0)
		return false
	}
	touStat.udp.Store(1) // some link runs in a carrier, or is kept warm beside one
	m.mu.Lock()
	defer m.mu.Unlock()
	by := map[string]*path{}
	for _, ml := range m.links {
		if ml.mtr == nil || ml.mtr.path == "" || !ml.link.Alive() {
			continue
		}
		p := by[ml.mtr.path]
		if p == nil {
			p = &path{}
			if LBUDPWant != nil {
				p.udp, _ = LBUDPWant(ml.mtr.path)
			}
			p.dead = LBUDPDead != nil && LBUDPDead(ml.mtr.path)
			by[ml.mtr.path] = p
		}
		if !ml.retiring && !ml.draining {
			p.n++
		}
	}
	var warm, dead int64
	changed := false
	// the ones already warm first, then by age
	for _, had := range [2]bool{true, false} {
		for _, ml := range m.links {
			if ml.mtr == nil || ml.mtr.udp || ml.warm != had || ml.link == nil {
				continue
			}
			p := by[ml.mtr.path]
			ok := p != nil && p.udp && !p.dead && ml.link.Alive() && !ml.retiring && !ml.draining && !ml.degraded && !ml.zduOld && !stripeOn(ml) && p.warm < TouWarm(p.n)
			if ok {
				p.warm++
				warm++
			}
			if ok != had {
				// not again in this pass: a mark taken off here is not candidate for the second round
				ml.warm, changed = ok, true
			}
		}
	}
	for _, ml := range m.links {
		if ml.mtr == nil || !ml.mtr.udp {
			continue
		}
		p := by[ml.mtr.path]
		d := touKick && p != nil && p.dead
		if d {
			dead++
			ml.suspect = true
			if m.touDied == nil {
				m.touDied = map[string]time.Time{}
			}
			m.touDied[ml.mtr.path] = time.Now()
		}
		if ml.mtr.touDead.Load() != d {
			ml.mtr.touDead.Store(d)
			changed = true
			died = died || d
		}
	}
	if died {
		touStat.deaths.Add(1)
	}
	if changed {
		m.b327Bump()
	}
	touStat.warm.Store(warm)
	touStat.dead.Store(dead)
	return died
}

// touMute: a plain link of a path whose carrier died lately that let nothing
// through for touSilent in one direction, with bytes out (a raw connection has
// only the rescue).
func touMute(mtr *linkMeter, now int64) bool {
	if !touRetry || !mtr.touFall.Load() {
		return false
	}
	if mtr.touOut.Load() {
		return true
	}
	rd, wr, ps := mtr.marks()
	return rd != 0 && wr > rd && time.Duration(now-rd) >= touSilent && time.Duration(now-ps) >= touSilent
}

// touRetryAgain: a rescue's one retry that found no link is not used up. After
// a carrier death on the only path it comes 1 s in, when no plain link may be
// up yet; lab2: 26 such retries, new connections then waited out the 16 s cut.
func touRetryAgain() bool {
	if !touRetry || !touKick || touStat.dead.Load() == 0 && touStat.fall.Load() == 0 {
		return false
	}
	touStat.rejoin.Add(1)
	return true
}

// touSilentLocked adds the links of dead carriers, and touMute ones, to the rescue's silent links
// (mconn_rescue_watch.go), if there is any other link to go to: the ordinary
// rule needs a second path that hears.
func (m *LinkManager) touSilentLocked(set map[any]bool) map[any]bool {
	if !touKick || touStat.dead.Load() == 0 && touStat.fall.Load() == 0 {
		return set
	}
	var dead []Link
	live, now := false, ctrlNow()
	for _, ml := range m.links {
		if ml.mtr == nil || !ml.link.Alive() {
			continue
		}
		if ml.mtr.touDead.Load() || touMute(ml.mtr, now) {
			dead = append(dead, ml.link)
		} else if !ml.suspect && !ml.draining {
			live = true
		}
	}
	if !live {
		return set
	}
	for _, l := range dead {
		if set == nil {
			set = map[any]bool{}
		}
		set[l] = true
	}
	return set
}

// touLane tells the links of one path apart by their carrier.
func touLane(ml *managedLink) string {
	if ml.mtr.udp {
		return ml.mtr.path + "~udp"
	}
	return ml.mtr.path + "~tcp"
}

// touLanesLocked is dupPathsCoreLocked's answer when no other path is
// healthy: the warm links of the avoided links' path, if those are on UDP.
func (m *LinkManager) touLanesLocked(avoid []any) (skip, healthy map[string]bool) {
	if touWarmN == 0 || touStat.warm.Load() == 0 {
		return nil, nil
	}
	for _, ml := range m.links {
		if ml.mtr == nil || ml.mtr.path == "" || !ml.link.Alive() || !avoided(ml.link, avoid) {
			continue
		}
		if skip == nil {
			skip = map[string]bool{}
		}
		skip[touLane(ml)] = true
	}
	for _, ml := range m.links {
		if ml.warm && ml.link.Alive() && !ml.suspect && !skip[touLane(ml)] && skip[ml.mtr.path+"~udp"] {
			if healthy == nil {
				healthy = map[string]bool{}
			}
			healthy[touLane(ml)] = true
		}
	}
	if healthy == nil {
		return nil, nil
	}
	return skip, healthy
}

// inPaths: a set of dupPathsCoreLocked has ml's path (or carrier lane).
func inPaths(set map[string]bool, ml *managedLink) bool {
	return len(set) > 0 && (set[mlPath(ml)] || ml.mtr != nil && (ml.warm || ml.mtr.udp) && set[touLane(ml)])
}

// touLaneSet: set names carrier lanes, not paths.
func touLaneSet(set map[string]bool) bool {
	for p := range set {
		return len(p) > 4 && p[len(p)-4] == '~'
	}
	return false
}

// touKickConns wakes the connections whose every live sub is on a dead
// carrier's link; their next tick opens one elsewhere (touKickLocked).
func touKickConns() {
	now := time.Now()
	rrConns.Range(func(k, _ any) bool {
		m := k.(*mConn)
		m.mu.Lock()
		hit := m.iran && m.lite && !m.ended && !m.closing && (m.touAllDeadLocked() || touRetry && m.touStandLocked(m.subs, now) > 0)
		m.mu.Unlock()
		if hit {
			m.kickMgr()
		}
		return true
	})
}

// touStandLocked: every sub of m outside a dead carrier is on a plain link of a
// path whose carrier died lately, and stands: how many those are, 0 otherwise.
func (m *mConn) touStandLocked(subs []*msub, now time.Time) int {
	n, nowc := 0, ctrlNow()
	for _, s := range subs {
		if s.dead || s.retired {
			continue
		}
		mtr := dcSubMeter(s)
		if touDead(mtr) {
			continue
		}
		if mtr == nil || !mtr.touFall.Load() {
			return 0
		}
		rx := monoTime(s.lastRecv.Load())
		if now.Sub(rx) < touRetryAfter || !s.lastPush.After(rx) {
			return 0 // it heard, or nothing was sent since it last did
		}
		// touLate: the mark's TCP_INFO look, at most touLoopT old (no system
		// call per connection). Silent: the peer's data does not get through.
		if !mtr.touLate.Load() && time.Duration(nowc-mtr.lastRd.Load()) <= touSilent {
			return 0
		}
		n++
	}
	return n
}

func (m *mConn) touAllDeadLocked() bool {
	n := 0
	for _, s := range m.subs {
		if s.dead || s.retired {
			continue
		}
		if !touDead(dcSubMeter(s)) {
			return false
		}
		n++
	}
	return n > 0
}

// touHasLive: a link that is neither suspect nor in a dead carrier.
func (m *LinkManager) touHasLive() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, ml := range m.links {
		if ml.mtr != nil && ml.link.Alive() && !ml.suspect && !ml.draining && !ml.mtr.touDead.Load() {
			return true
		}
	}
	return false
}

// touKickLocked (Iran lite, under m.mu, from the tick): one sub on a live link
// for a connection left with dead-carrier links only. It returns when to look
// again (0: nothing to do).
func (m *mConn) touKickLocked(live []*msub, now time.Time) time.Duration {
	if !touKick || touStat.dead.Load() == 0 && touStat.fall.Load() == 0 || m.mode != planeLight || m.ended || m.closing || m.handshaking || m.peerFin || len(live) == 0 {
		return 0
	}
	again := 0
	if !m.touAllDeadLocked() {
		if !touRetry {
			return 0
		}
		if again = m.touStandLocked(live, now); again == 0 || again >= touRetryMax || now.Sub(m.touAgainAt) < touRetryAfter {
			return 0 // touKickConns looks again
		}
		if now.Sub(m.touAgainAt) > touFallFor {
			m.touAgain = 0
		}
		if m.touAgain >= 2*touRetryMax { // a server that is slow to answer looks like this, too
			return 0
		}
		if m.touFirstLocked() == touFirstNo { // a plain join would be refused after mconnJoinWait and end the connection
			touStat.noFirst.Add(1)
			m.touAgain++ // not looked at for ever
			m.touAgainAt = now
			return 0
		}
	} else if len(live) > 4 && (!touRetry || len(live) > touDeadMax) {
		return 0 // the dark opens may have gone on the carrier's links until it was known dead
	}
	if m.lightOpening || m.stOpening || now.Before(m.lightRetryAt) {
		return touLoopT
	}
	var e *mconnEdge
	for _, s := range live {
		if (s.closeHS || s.closeAfter) && !(touRetry && touDead(dcSubMeter(s))) || s.gated {
			return 0
		}
		if ms, ok := s.rw.(*mconnSub); ok && ms.edge != nil {
			e = ms.edge
		}
	}
	if e == nil || e.lm == nil {
		return 0
	}
	if !e.lm.touHasLive() || !l478OpenOK() {
		touStat.wait.Add(1)
		return touLoopT
	}
	m.lightOpening = true
	if again == 0 {
		touStat.kicked.Add(1)
		m.tr.ev("tou: every sub's link is in a dead UDP carrier: open one elsewhere")
	} else {
		touStat.again.Add(1)
		m.touAgain++
		m.tr.ev("tou: the %d new subs' links stand: open one more", again)
	}
	m.touAgainAt = now
	if touRetry { // the join gets what no heard sub carries (mconn_l584_closehole.go)
		m.l584At, m.l584Lo = now, 0
	}
	avoid := make([]any, 0, len(live)+len(m.deadKeys)+2)
	for _, s := range live {
		avoid = append(avoid, avoidKey(s.key))
	}
	avoid = append(avoid, m.deadAvoidLocked()...)
	avoid = append(avoid, e.lm.touAvoid()...)
	avoid = l480WithLiveAlways(m.l499FirstRescueLocked(avoid))
	go func() { m.l498OpenLight(avoid); l478OpenDone() }()
	return touLoopT
}

// touHoldUpgradeLocked (Iran, under m.mu, rawTick): the raw first sub is in a
// UDP carrier and what it sent is overdue. An upgrade begun now has its raw
// tail on that link; if the carrier just died neither the handshake nor a
// rescue (refused while it runs) gets past it until UDP is back. It stays raw
// and asks again at the next tick; the rescue takes it if the carrier is dead.
func (m *mConn) touHoldUpgradeLocked() bool {
	if !touKick || m.raw1 == nil {
		return false
	}
	mtr := dcSubMeter(m.raw1)
	if mtr == nil || !mtr.udp {
		return false
	}
	l, ok := m.raw1.key.(Link)
	if !ok {
		return false
	}
	st, ok := linkTCPStatsOf(l)
	if !mtr.touDead.Load() && (!ok || !touOverdue(st)) {
		return false
	}
	touStat.held.Add(1)
	return true
}

// touOverdue: data unacknowledged for clearly longer than a round trip.
func touOverdue(st tcpStat) bool {
	return st.unacked > 0 && (st.backoff > 0 || st.lastAck > time.Duration(st.minRttUs)*time.Microsecond*3/2+60*time.Millisecond)
}

// touKeepMin: how long a chunk on a UDP carrier's link stays kept while the
// link has anything unacknowledged: past the carrier's own death verdict.
const touKeepMin = 3 * time.Second

// touKeepAge: "no RTO loss yet" is no proof of delivery in the first few
// hundred ms after a UDP death. The 1 s tick dropped chunks 590 ms old with 24
// packets unacknowledged; both copies were lost and nothing was left to resend
// (lab2 rc15p30: 16 s until UDP came back, about 1 cut in 10 of 40 users).
func touKeepAge(x *msub, age time.Duration) time.Duration {
	if !touKick {
		return age
	}
	if mtr := dcMeterOf(x); mtr == nil || !mtr.udp {
		return age
	}
	return max(age, touKeepMin)
}
