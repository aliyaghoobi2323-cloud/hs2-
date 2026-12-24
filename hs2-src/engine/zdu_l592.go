package engine

import (
	"context"
	"fmt"
	"log"
	"sync/atomic"
	"time"
)

// l592: a hand-off while many paths are cut, and one right after the other
// side's. Three independent parts, each with its own key (default on, only
// with HS2_ZDU=1).
//
// The fault (gate rc15p18 Z5/Z6): Iran gives new connections to a new exit
// once it holds half as many links as the OLD exit has alive
// (zduPhaseOf); the new exit serves nobody before GO (zduWaitGO), and it sends
// READY only at half of the pool TARGET. With 7 of 8 Iran addresses cut the
// old exit had ~31 links and the target was 168: 24 new links were enough for
// Iran and far from the 84 the exit waited for. For the rest of the 20 s warm
// wait a share of all new connections sat held in the new exit and ended with
// a reset when it gave up.
//
// HS2_L592_GOSIGNAL (both sides): the new exit sets capExtZDUHeld in its
// kindInfo answer until GO. Iran keeps the older generation current while the
// newest one is held, whatever the counts, and asks again on a few of its
// links until the answer comes without the bit. An older Iran skips the bit,
// an older exit never sets it: both as before.
//
// HS2_L592_CUTCHECK: do not start (old process), or give up at once instead
// of after the whole warm wait (new process), when the hand-off cannot get its
// links: over half of the exit's path weight is cut, or fewer links are alive
// than READY needs. The new process also gives up when a user has been held
// for l592HeldMax while the links are missing (an older Iran, a cut the judge
// has not seen yet). Giving up is the existing "failed" path: nothing paused,
// the old process serves.
//
// HS2_L592_SURPLUS: the boost of an old Iran asks for its target twice. An
// exit that holds more links than that (just after its own hand-off or a
// cut) dialed nothing and the new Iran got 0 links in 20 s. The exit now
// starts its boot spares also when the raised ask is met by links it already
// has, and Iran's boost counts the links alive, not only the target.
var (
	l592GoSignal = envBoolDefault("HS2_L592_GOSIGNAL", true)
	l592CutCheck = envBoolDefault("HS2_L592_CUTCHECK", true)
	l592Surplus  = envBoolDefault("HS2_L592_SURPLUS", true)
	l592HeldMax  = time.Duration(envIntDef("HS2_L592_HELD_MS", 3000)) * time.Millisecond
	l592Ask      = 300 * time.Millisecond
)

// capExtZDUHeld: this exit is a hand-off child before GO.
const capExtZDUHeld uint32 = 1 << 21

const l592Askers = 4 // links that ask a held exit again at a time, per pool

var (
	l592HeldAt atomic.Int64 // when the first user stream was held (monoNano, 0: none)
	l592HeldN  atomic.Int64 // user streams held before GO
	l592HoldN  atomic.Int64 // Iran: phase scans that kept a held generation out
)

func init() {
	if zduOn.Load() {
		log.Printf("l592: gosignal=%v cutcheck=%v surplus=%v held max %s", l592GoSignal, l592CutCheck, l592Surplus, l592HeldMax)
	}
}

// l592InfoExt is the exit's held bit.
func l592InfoExt() uint32 {
	if l592GoSignal && zduHold.Load() {
		return capExtZDUHeld
	}
	return 0
}

func (pi *peerInfo) zduHeld() bool { return pi.zdu() && pi.Ext&capExtZDUHeld != 0 }

// l592Held: the link's exit answered "held" and no link has seen its GO yet.
func (m *LinkManager) l592Held(pi *peerInfo) bool {
	if !l592GoSignal || !pi.zduHeld() {
		return false
	}
	g := m.zdu.l592Go.Load()
	return g == nil || *g != pi.Inst
}

// l592WaitGo asks the held exit behind l again until it answers without the
// bit; at most l592Askers links of the pool ask, the others wait for them.
func (m *LinkManager) l592WaitGo(ctx context.Context, l Link, mine peerInfo) {
	mtr := linkMeterOf(l)
	ro, ok := l.(rawStreamOpener)
	if mtr == nil || !ok {
		return
	}
	asker := false
	defer func() {
		if asker {
			m.zdu.l592Ask.Add(-1)
		}
	}()
	for {
		pi := mtr.peerInfo.Load()
		if !m.l592Held(pi) || !sleepCtx(ctx, l592Ask) || !l.Alive() {
			return
		}
		if !asker {
			if m.zdu.l592Ask.Add(1) > l592Askers {
				m.zdu.l592Ask.Add(-1)
				continue
			}
			asker = true
		}
		if v, err := exchangeInfo(ro, mine); err == nil && v.zdu() && !v.zduHeld() {
			mtr.peerInfo.Store(&v)
			m.exitInfo.Store(&v)
			m.l592Opened(v.Inst)
			return
		}
	}
}

// l592Opened: the exit instance got GO; every link of it counts from now on.
func (m *LinkManager) l592Opened(in zduInst) {
	m.zdu.l592Go.Store(&in)
	m.zdu.gen.Add(1)
	m.mu.Lock()
	m.zduRefreshLocked()
	m.mu.Unlock()
}

// l592NoteHeld records a user stream held before GO.
func l592NoteHeld() {
	l592HeldN.Add(1)
	l592HeldAt.CompareAndSwap(0, monoNano(time.Now()))
}

// cutWeight is the weight of the LB's paths that are cut or cooled, and of all.
func (b *LB) cutWeight() (cut, all int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.auto2On() || b.judge == nil {
		return 0, 0
	}
	now := b.now()
	for j, p := range b.paths {
		if p.Weight <= 0 || p.Gone {
			continue
		}
		all += p.Weight
		if q := b.judge.p[p.Name()]; q != nil && q.cut || j < len(b.until) && b.until[j].After(now) {
			cut += p.Weight
		}
	}
	return
}

// l592WideCut: over half of the dialing side's path weight is cut.
func l592WideCut() (wide bool, pct int) {
	lbSeedReg.mu.Lock()
	lbs := append([]*LB(nil), lbSeedReg.lbs...)
	lbSeedReg.mu.Unlock()
	for _, b := range lbs {
		if c, a := b.cutWeight(); a > 0 {
			pct = max(pct, 100*c/a)
			wide = wide || 2*c > a
		}
	}
	return
}

// l592Good counts the pool's live links on paths its own judge has not cut
// (Iran: a cut path's links stay "alive" for a while).
func (m *LinkManager) l592Good() (n int) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, ml := range m.links {
		if !ml.link.Alive() || ml.zduOld {
			continue
		}
		if st := m.steer; st != nil && st.judge != nil {
			if q := st.judge.p[mlPath(ml)]; q != nil && q.cut {
				continue
			}
		}
		n++
	}
	return
}

// ZDUStartCheck is the old process's check before it spawns the new one: ""
// or why the hand-off could not get its links now.
func ZDUStartCheck() string {
	if !l592CutCheck {
		return ""
	}
	if w, pct := l592WideCut(); w {
		return fmt.Sprintf("%d%% of the path weight is cut", pct)
	}
	zduLMs.mu.Lock()
	ls := append([]*LinkManager(nil), zduLMs.l...)
	zduLMs.mu.Unlock()
	for _, m := range ls {
		if n, need := m.l592Good(), zduNeedOf(m.Target()); !m.closing.Load() && n < need {
			return fmt.Sprintf("%d links alive on paths that are not cut, a new process needs %d", n, need)
		}
	}
	if p := zduExitPoolRef.Load(); p != nil {
		p.mu.Lock()
		n, need := p.live, zduNeedOf(p.want)
		p.mu.Unlock()
		if n < need {
			return fmt.Sprintf("%d links up, a new process needs %d", n, need)
		}
	}
	return ""
}

// ZDUCutCheck (l603) is ZDUStartCheck for a hand-off that is refused for its
// peers anyway: only what a path cut explains. Over half of the path weight
// cut (Iran: over half of the paths), or too few links on good paths while
// others are on paths the judge has cut. A pool that is merely short of links (just started, just after a drain
// end) is "": the upgrade script's one wait for the peers stays as it was.
func ZDUCutCheck() string {
	if !l592CutCheck {
		return ""
	}
	if w, pct := l592WideCut(); w {
		return fmt.Sprintf("%d%% of the path weight is cut", pct)
	}
	zduLMs.mu.Lock()
	ls := append([]*LinkManager(nil), zduLMs.l...)
	zduLMs.mu.Unlock()
	for _, m := range ls {
		if m.closing.Load() {
			continue
		}
		on, cut, all := m.l603OnCut()
		if n, need := m.l592Good(), zduNeedOf(m.Target()); n < need && on > 0 {
			return fmt.Sprintf("%d links alive on paths that are not cut (%d on cut ones), a new process needs %d", n, on, need)
		}
		if 2*cut > all {
			return fmt.Sprintf("%d of %d paths are cut", cut, all)
		}
	}
	return ""
}

// l603OnCut counts the pool's live links on paths its judge has cut, and the
// judge's paths: cut, all.
func (m *LinkManager) l603OnCut() (on, cut, all int) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	st := m.steer
	if st == nil || st.judge == nil {
		return
	}
	for _, q := range st.judge.p {
		if all++; q.cut {
			cut++
		}
	}
	for _, ml := range m.links {
		if !ml.link.Alive() || ml.zduOld {
			continue
		}
		if q := st.judge.p[mlPath(ml)]; q != nil && q.cut {
			on++
		}
	}
	return
}

// ZDUGiveUp is the new process's check while it waits for its links: "" or
// why it should give up now. links and need as in the warm wait.
func ZDUGiveUp(links, need int) string {
	if !l592CutCheck || links >= need {
		return ""
	}
	if w, pct := l592WideCut(); w {
		return fmt.Sprintf("%d%% of the path weight is cut", pct)
	}
	if at := l592HeldAt.Load(); at != 0 && l592HeldMax > 0 {
		if d := time.Duration(monoNano(time.Now()) - at); d >= l592HeldMax {
			return fmt.Sprintf("a user has been held for %s", fmtDur(d))
		}
	}
	return ""
}

// l592Boost is an Iran pool's handover boost: its target, or the links alive
// when the pool holds more.
func (m *LinkManager) l592Boost() int {
	b := max(m.Target(), 0)
	if l592Surplus && b > 0 {
		b = max(b, m.alive())
	}
	return b
}

// l592SurplusAskLocked: asked is a handover boost (a jump over the last ask
// prev) that the exit's present links already meet. It lasts until the ask
// falls back. grown: slots setTarget started for this ask. Caller holds p.mu.
func (p *exitPool) l592SurplusAskLocked(asked, prev, grown int) bool {
	if !l592Surplus || !zduOn.Load() || p.want == 0 {
		return false
	}
	if p.l592Lo > 0 {
		if asked < p.l592Lo {
			p.l592Lo = 0
		}
		return p.l592Lo > 0
	}
	if prev > 0 && grown == 0 && asked-prev >= zduBootJump(prev) {
		p.l592Lo = prev + (asked-prev+1)/2
		return true
	}
	return false
}

// l592Line: the mem-line part, once something was held.
func l592Line() string {
	h, u := l592HoldN.Load(), l592HeldN.Load()
	if h == 0 && u == 0 {
		return ""
	}
	return fmt.Sprintf(" l592: hold=%d heldusers=%d", h, u)
}
