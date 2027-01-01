package engine

import (
	"fmt"
	"os"
	"time"
)

// l95b HS2_L95_FALLFILL (default on, =0 off; each side for itself; nothing of it
// runs without HS2_L95_DIRFALL): the links a path needs in an emergency.
//
// A link in a closed carrier is not dead to TCP or smux for about 20 s, and it
// must not be: the carrier may come back. So may a plain link of the direction
// that was left. But each holds a slot of the exit's pool, and the spares
// dialed beside them before the decision fill the pool's cap for spares with
// links in the dead direction. The new direction then got no link, or one to
// three, until the old ones timed out (lab: "0 dialed beside them", eight links
// 22 s after the closing).
//
// Here the exit dials beside them: one link for each that stands in a path's
// way, at most the path's share. Such links do not count for the cap. None is
// closed. On Iran these arrivals serve at once, and when the pool is over its
// target the links that stand are the first to take no new connections.
var l95FallFill = os.Getenv("HS2_L95_FALLFILL") != "0"

const fallBatch = 6 // dials under way at most

func (b *LB) setFallDial(f func(n, stuck int) (started, slots, want int)) {
	b.mu.Lock()
	b.fallDial = f
	b.mu.Unlock()
}

// fallNeedLocked: how many links path j lacks now, and how many of the
// balancer's links stand in a carrier or direction their emergency path left.
// Caller holds b.mu.
func (b *LB) fallNeedLocked(j, target int, now time.Time) (need, stuck, all int) {
	name := b.paths[j].Name()
	cur := b.curInstLocked()
	for k, i := range b.held {
		n := b.paths[i].Name()
		if _, fell := b.turnedDir[n]; !fell {
			continue
		}
		if h := b.hooks[k]; h.mtr != nil && !b.onCarrierLocked(n, h.mtr) && !zduOlder(h.mtr, cur) {
			all++
			if i == j {
				stuck++
			}
		}
	}
	if _, fell := b.turnedDir[name]; !fell || stuck == 0 || !b.eligibleLocked(j, now) {
		return 0, stuck, all
	}
	if q := b.judgeOfLocked(name); q != nil && q.cut {
		return 0, stuck, all
	}
	eff, w := b.effWeightsLocked(), 0
	for i := range b.paths {
		if b.eligibleLocked(i, now) {
			w += eff[i]
		}
	}
	want := lb2Keep
	if w > 0 {
		want = max(want, min(stuck, (target*eff[j]+w-1)/w))
	}
	pend := 0
	for _, q := range b.minPins {
		if q.path == name && !now.After(q.until) {
			pend++
		}
	}
	need = min(want-b.ownLinksLocked(j)-pend, fallBatch-pend)
	// links that do not last are not made without end
	return max(0, min(need, want+turnExtra-b.fallN[name])), stuck, all
}

// FallFill dials what path name lacks in its emergency; called once a second
// while it lasts. It returns a line for the log, "" when nothing was done.
func (b *LB) FallFill(name string) string {
	if !l95FallFill {
		return ""
	}
	b.mu.Lock()
	f, wf := b.fallDial, b.spareWant
	b.mu.Unlock()
	if f == nil || wf == nil {
		return ""
	}
	target := wf() // the pool's lock, not under b.mu
	b.mu.Lock()
	j := b.indexLocked(name)
	if j < 0 {
		b.mu.Unlock()
		return ""
	}
	now := b.now()
	need, stuck, all := b.fallNeedLocked(j, target, now)
	if need == 0 {
		b.mu.Unlock()
		return ""
	}
	for i := 0; i < need; i++ { // before the slots start: each takes one
		b.minPins = append(b.minPins, sparePin{path: name, until: now.Add(5 * time.Second), turn: true})
	}
	b.mu.Unlock()
	got, slots, want := f(need, all)
	b.mu.Lock()
	for i := len(b.minPins) - 1; i >= 0 && need > got; i-- {
		if q := b.minPins[i]; q.turn && q.path == name {
			b.minPins = append(b.minPins[:i], b.minPins[i+1:]...)
			need--
		}
	}
	if b.fallN == nil {
		b.fallN = map[string]int{}
	}
	b.fallN[name] += got
	b.mu.Unlock()
	if got == 0 {
		return ""
	}
	return fmt.Sprintf("%d link(s) dialed the new way beside %d that stand (pool: %d slots, target %d)", got, stuck, slots, want)
}

// PoolText: the exit pool's slots and target, for the log.
func (b *LB) PoolText() string {
	b.mu.Lock()
	f := b.fallDial
	b.mu.Unlock()
	if f == nil {
		return "no pool"
	}
	_, slots, want := f(0, 0)
	return fmt.Sprintf("pool: %d slots, target %d", slots, want)
}

// addSpareFall starts n spare slots, stuck slots not counted for the ceiling.
func (p *exitPool) addSpareFall(n, stuck int) (started, slots, want int) {
	if zduDraining.Load() {
		return
	}
	_, hi := p.bounds() // not under p.mu
	p.mu.Lock()
	defer p.mu.Unlock()
	slots, want = len(p.slots), p.want
	if p.outage || p.want <= 0 {
		return
	}
	for cur := p.curSlotsLocked() - stuck; started < n && cur < hi; cur++ {
		p.startSlotLocked()
		p.slots[len(p.slots)-1].spare = true
		started++
	}
	return
}

// ---- Iran ------------------------------------------------------------------------

// fallArrivalLocked: ml came in an emergency of its path and takes the place of
// one that stands. Caller holds m.mu.
func (m *LinkManager) fallArrivalLocked(ml *managedLink, path string) bool {
	if m.turnArrival(ml, path) { // lb_l105_way.go
		return true
	}
	if !l95FallFill || ml.mtr == nil || !newWay(ml.mtr) || !m.fallPathLocked(path, m.now()) {
		return false
	}
	own, stand := 0, 0
	for _, x := range m.links {
		if x == ml || mlPath(x) != path || x.mtr == nil || !x.link.Alive() {
			continue
		}
		switch {
		case !newWay(x.mtr):
			stand++
		case x.serving():
			own++
		}
	}
	return own < stand
}

// fallSpent: ml stands in the carrier or direction its path left in an
// emergency: first to take no new connections when the pool is over its
// target; it closes only once it is empty. Caller holds m.mu.
func (m *LinkManager) fallSpent(ml *managedLink) bool {
	return l95FallFill && ml.mtr != nil && m.fellOld(mlPath(ml), ml)
}

// fallKick: the first link of an emergency has come. What was held against the
// path goes and the path test starts on it now, not at the next look (up to 2 s).
func (m *LinkManager) fallKick(ml *managedLink) {
	if !l95FallFill || ml.mtr == nil || !newWay(ml.mtr) {
		return
	}
	k := mlPath(ml)
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.fallPathLocked(k, m.now()) {
		return
	}
	st := m.steer
	if st == nil || st.carrier[k] == tcpFell {
		return
	}
	m.turnTickLocked(m.now())
	if st.carrier[k] != tcpFell || st.p61 == nil {
		return
	}
	if p := st.p61.p[k]; p != nil && (p.sus || p.doubt) && p.flight < p61Flight {
		var ls []*managedLink
		for _, x := range m.links {
			if mlPath(x) == k && x.link.Alive() {
				ls = append(ls, x)
			}
		}
		m.p61TestLocked(k, p, ownLinksOf(ls))
	}
}

// fallProvenLocked: the path test passed in an emergency: the "cut" that the
// test itself held against the path goes now, not at the next look. Caller holds m.mu.
func (m *LinkManager) fallProvenLocked(k string) {
	st := m.steer
	if !l95FallFill || !st.active || st.carrier[k] != tcpFell || !st.turnProven(k) {
		return
	}
	if _, in := st.repShare[k]; !in {
		return
	}
	delete(st.p61Out, k)
	st.repCut[k], st.repOK[k], st.repFactor[k], st.repLoss[k] = false, false, 1, 0
	st.repShare[k] = max(st.repShare[k], st.repSet[k])
}
