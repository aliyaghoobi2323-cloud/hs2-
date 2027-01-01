package engine

import (
	"fmt"
	"os"
	"sync/atomic"
	"time"
)

// HS2_TOU_LAST (default on): on a path that runs over UDP, no traffic is
// placed on the links that are on plain TCP while the carrier is alive.
//
// ml.warm alone did not do that. Tunnel 2, 2026-12-30: 84 MB through the tun
// ran at 363 Mbit/s, the next at 26: the L3 lane and the plain rendezvous
// (either server picks for what it sends) knew nothing of the carrier, and the
// one plain link took 115 MB with 22 % resent. And the warm mark comes off a
// degraded link, which on such a path is the usual state ("warm links 0"
// there): the link was then an ordinary one to every pick.
//
// linkMeter.touLast marks, on both servers, every plain link of a path in UDP,
// warm or not, once a quarter of the path's links (or of the tunnel's) are up in
// a carrier, until none is or the path's is down; then the links in the dead carrier have it, each
// until it is heard again.
// All picks take a marked link after every other one: Iran's (touPass: first
// subs, joins, rescues, the old one-stream path), the stripe's (never), the
// stripe sender's, and the tun's (touL3). Only the second copy of a light
// connection asks for one, by its lane (touLanesLocked), or the tun's.
var touLastOn = os.Getenv("HS2_TOU_LAST") != "0"

var touLastStat struct {
	links        atomic.Int64 // marked now
	first, joins atomic.Uint64
	l3           atomic.Uint64
}

// touLastGen changes with any mark (the tun's cached link list).
var touLastGen atomic.Uint64

func touLastPart() string {
	return fmt.Sprintf(", links kept for last %d (picked all the same: first %d, joins and copies %d; tun link lists without them %d)",
		touLastStat.links.Load(), touLastStat.first.Load(), touLastStat.joins.Load(), touLastStat.l3.Load())
}

func touLast(m *linkMeter) bool { return m != nil && m.touLast.Load() }

// touLastLink is one live link as touLastMark sees it.
type touLastLink struct {
	mtr    *linkMeter
	path   string
	dead   bool // it runs in a dead carrier its path has left for its other one
	usable bool // takes traffic: not on its way out, not silent
}

// touLastMark sets the marks of ls, a tunnel's live links. inUDP: the path's
// links belong in its carrier; dead: that carrier is down; prev: how many this
// tunnel had marked.
func touLastMark(ls []touLastLink, prev *int64, inUDP, dead func(path string) bool) (changed bool) {
	type path struct {
		udp, n          int // usable links; udp: that do not stand
		had, want, dead bool
	}
	by := map[string]*path{}
	now := ctrlNow()
	stands := make([]bool, len(ls))
	for i, l := range ls {
		p := by[l.path]
		if p == nil {
			p = &path{want: touLastOn && inUDP(l.path), dead: dead(l.path)}
			by[l.path] = p
		}
		if l.mtr.udp {
			stands[i] = l.mtr.touStands(p.dead || l.dead, now)
		}
		if l.usable {
			p.n++
			if l.mtr.udp && !stands[i] {
				p.udp++
			}
		}
		p.had = p.had || !l.mtr.udp && l.mtr.touLast.Load()
	}
	n, udp := 0, 0 // of the tunnel, without what is in a dead carrier
	for _, p := range by {
		if n += p.n; !p.dead {
			udp += p.udp
		}
	}
	marked := int64(0)
	for i, l := range ls {
		p := by[l.path]
		on := false
		switch {
		case !touLastOn:
		case l.mtr.udp:
			on = p.dead || l.dead || stands[i]
		case p.want && !p.dead && (p.udp > 0 || udp > 0):
			// The first few links in the carrier do not get a whole pool's
			// users. A path with a small share may have no link in its carrier
			// yet (its two plain ones wait for their users to end): the other
			// paths' do (lab2: 3 Mbit/s through the tun on one of those two).
			// They are measured without p's own links, as the other paths' own
			// rule is: with 4 of 15 up the large path's plain links were marked
			// and the small path's two, both losing 22 %, were not (5 of 17
			// asked), and new users went there in a row (lab2 stage 18).
			on = p.had || p.udp > 0 && 4*p.udp >= p.n || 4*udp >= max(n-p.n, p.n)
		}
		if on {
			marked++
		}
		if l.mtr.touLast.Swap(on) != on {
			l.mtr.touLastAt.Store(now)
			changed = true
		}
	}
	touLastStat.links.Add(marked - *prev) // a process may have more tunnels
	*prev = marked
	if changed {
		touLastGen.Add(1)
	}
	return changed
}

// touBackFor bounds touStands: an idle link may have nothing to hear.
const touBackFor = 20 * time.Second

// touStands (the marking goroutine): a link in a carrier that was dead has not
// been heard since it is back. Its TCP waits out the backoff the outage left:
// lab2, 3 s after the carrier was up a new connection went on one last read
// 13 s ago, backoff 5, with every plain link kept for last, and timed out.
func (m *linkMeter) touStands(dead bool, now int64) bool {
	if dead {
		m.touDeadAt = now
		return true
	}
	if m.touDeadAt != 0 && (m.lastRd.Load() > m.touDeadAt || m.lastRd.Load() == 0 || now-m.touDeadAt > int64(touBackFor)) {
		m.touDeadAt = 0
	}
	return m.touDeadAt != 0
}

// touPass: the picks look at the links in tiers (serving, retiring, ..., any).
// While links are marked, touPasses more rounds come before those: tiers 0 to 2
// without them, then the degraded ones too. pass counts from touPass0.
const touPasses = 4

func touPass0() int {
	if touLastStat.links.Load() == 0 {
		return touPasses
	}
	return 0
}

// touPass is the tier of a pass and whether it leaves ml out.
func touPass(pass int, ml *managedLink) (tier int, skip bool) {
	switch {
	case pass >= touPasses:
		return pass - touPasses, false
	case touLast(ml.mtr):
		return 0, true
	case pass == touPasses-1:
		return 3, ml.draining || ml.suspect || ml.zduOld
	}
	return pass, false
}

// touFirstPick (pickFirstLite, after every step): the steps that leave a
// waiting or silent link may have found only a marked one. Another link in the
// carrier is still better, unless it stands or is silent itself.
func (e *mconnEdge) touFirstPick(l Link, rel func()) (Link, func()) {
	if !touLast(linkMeterOf(l)) {
		return l, rel
	}
	if ol, orel, ok := e.lm.pickSkip(e.failed); ok {
		if m := linkMeterOf(ol); !touLast(m) && !l655Stuck(m) && !l488Avoid(m, ctrlNow()) {
			rel()
			return ol, orel
		}
		orel()
	}
	touLastStat.first.Add(1)
	return l, rel
}

// l3TouCur is an l3Set's link list without the marked ones (l3ZDUCur's way).
type l3TouCur struct {
	gen, zgen, tgen uint64
	zcut            bool
	cur             []*l3Link // nil: none marked, or all
}

// isTouLast: the link's meter has the mark.
func (l *l3Link) isTouLast() bool { return l != nil && l.touLast != nil && l.touLast.Load() }

// touL3 is links (zduLinks' answer) without the marked ones, if any other is
// alive. Caller holds s.mu (read).
func (s *l3Set) touL3(links []*l3Link, zcut bool) ([]*l3Link, bool) {
	if touLastStat.links.Load() == 0 {
		return links, false
	}
	g, zg, tg := s.gen.Load(), zduL3Gen.Load(), touLastGen.Load()
	c := s.tc.Load()
	if c == nil || c.gen != g || c.zgen != zg || c.tgen != tg || c.zcut != zcut {
		c = &l3TouCur{gen: g, zgen: zg, tgen: tg, zcut: zcut}
		cur := make([]*l3Link, 0, len(links))
		for _, l := range links {
			if !l.isTouLast() {
				cur = append(cur, l)
			}
		}
		if len(cur) > 0 && len(cur) < len(links) {
			c.cur = cur
			touLastStat.l3.Add(1)
		}
		s.tc.Store(c)
	}
	for _, l := range c.cur {
		if l.Alive() {
			return c.cur, true
		}
	}
	return links, false
}

// MarkCarriers (Kharej, once a second) sets the marks of the tunnel's links;
// dead: the path's carrier is down now.
// in: the path has two carriers and left this one (gre: the GRE one), which is dead.
func (b *LB) MarkCarriers(dead func(path string) bool, in ...func(path string, gre bool) bool) {
	b.mu.Lock()
	udp := map[string]bool{}
	for k, v := range b.carrier {
		udp[k] = v
	}
	var ls []touLastLink
	for k, h := range b.hooks {
		if i, ok := b.held[k]; ok && h.mtr != nil {
			n := b.paths[i].Name()
			d := h.mtr.udp && len(in) > 0 && in[0](n, h.mtr.gre)
			ls = append(ls, touLastLink{mtr: h.mtr, path: n, dead: d, usable: !d})
		}
	}
	b.mu.Unlock()
	for i := range ls { // not under b.mu: it asks who holds its own lock and then takes ours
		if dead, left, ok := spareOf(ls[i].mtr); ok {
			ls[i].dead, ls[i].usable = dead && left, !(dead && left)
		}
	}
	touLastMark(ls, &b.touMarked, func(p string) bool { return udp[p] }, dead)
}

// touLastTick (touLoop, after touMark) is Iran's side of it.
func (m *LinkManager) touLastTick() {
	var ls []touLastLink
	any := m.touMarked > 0
	m.mu.RLock()
	for _, ml := range m.links {
		if ml.mtr != nil && ml.mtr.path != "" && ml.link.Alive() {
			any = any || ml.mtr.udp
			d := ml.mtr.udp && outOfCarrier(ml.mtr) && deadCarrier(ml.mtr)
			ls = append(ls, touLastLink{mtr: ml.mtr, path: ml.mtr.path, dead: d, usable: !d && !ml.retiring && !ml.draining && !ml.suspect && !ml.zduOld})
		}
	}
	m.mu.RUnlock()
	if !any {
		m.touMoveReady.Store(false)
		return
	}
	want := func(p string) bool {
		if LBUDPWant == nil {
			return false
		}
		udp, known := LBUDPWant(p)
		return known && udp
	}
	if touLastMark(ls, &m.touMarked, want, func(p string) bool { return LBUDPDead != nil && LBUDPDead(p) }) {
		m.b327Bump()
	}
	m.touMoveReady.Store(touMoveReadyOf(ls))
}
