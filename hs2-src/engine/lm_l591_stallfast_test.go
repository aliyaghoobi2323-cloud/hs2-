package engine

import (
	"testing"
	"time"
)

const (
	l591A = "10.0.0.1>10.1.0.1"
	l591B = "10.0.0.1>10.1.0.2" // the same Iran IP
	l591C = "10.0.0.2>10.1.0.1"
)

// l591Run plays the loop's judge and filter every 100 ms for dur from now=0
// and returns the marks (ms) of path l591A. links gives the state at t (ms).
func l591Run(on bool, cleared bool, durMs int64, links func(t int64) []b399Obs) (marks []int64) {
	old := l591On.Load()
	l591On.Store(on)
	defer l591On.Store(old)
	ms := int64(time.Millisecond)
	base := int64(1_000_000) * ms
	hy := newB399Hyst()
	if cleared {
		hy.clear(l591A, base-20_000*ms)
		hy.clear(l591B, base-20_000*ms)
	}
	prev := map[string]time.Time{}
	for t := int64(0); t <= durMs; t += 100 {
		now := base + t*ms
		obs := links(t)
		for i := range obs { // ms relative to base -> ctrl ns
			obs[i].lastRd = base + obs[i].lastRd*ms
			if obs[i].pendSn != 0 {
				obs[i].pendSn = base + obs[i].pendSn*ms
			}
		}
		st, _ := b399Judge(obs, now, 300*ms, prev, 0, nil)
		l591Strong(st, obs)
		st = hy.filter(st, prev, now)
		if _, ok := st[l591A]; ok {
			if _, was := prev[l591A]; !was {
				marks = append(marks, t)
				prev[l591A] = time.Time{}
			}
		} else if _, was := prev[l591A]; was {
			delete(prev, l591A)
			hy.clear(l591A, now)
		}
	}
	return marks
}

// l591Dark: at t=0 path A (n links, pend of them writing) goes dark; B, the
// other path of the IP, too when both; C stays healthy.
func l591Dark(n, pend int, both bool) func(t int64) []b399Obs {
	return func(t int64) []b399Obs {
		obs := []b399Obs{{l591C, t - 20, 0}, {l591C, t - 30, 0}}
		for i := 0; i < n; i++ {
			for _, p := range []string{l591A, l591B} {
				o := b399Obs{path: p, lastRd: -int64(i % 5 * 10)}
				if i < pend {
					o.pendSn = 5 + int64(i%5)
				}
				if p == l591B && !both {
					o = b399Obs{path: p, lastRd: t - 25}
				}
				obs = append(obs, o)
			}
		}
		return obs
	}
}

// The l589 D1/D2 defect: one short mark in the last 60 s and a real dark of
// the path is marked after 3.3 s, not 0.3 s.
func TestL591DarkAfterShortMark(t *testing.T) {
	for _, c := range []struct {
		name        string
		on, cleared bool
		n, pend     int
		both        bool
		lo, hi      int64
	}{
		{"no history", false, false, 19, 17, true, 300, 500},
		{"history, key off: late", false, true, 19, 17, true, 3300, 3500},
		{"history, key on, whole IP", true, true, 19, 17, true, 300, 500},
		{"history, key on, one path", true, true, 19, 13, false, 300, 500},
		{"no history, key on", true, false, 19, 17, true, 300, 500},
		{"history, key on, half the links on both paths", true, true, 12, 6, true, 300, 500},
		{"history, key on, 3 of 11 links: weak, held", true, true, 11, 3, false, 3300, 3500},
		{"history, key on, 2 of 2 links: weak, held", true, true, 2, 2, false, 3300, 3500},
	} {
		m := l591Run(c.on, c.cleared, 5000, l591Dark(c.n, c.pend, c.both))
		if len(m) != 1 || m[0] < c.lo || m[0] > c.hi {
			t.Errorf("%s: marks at %v ms, want one in %d-%d", c.name, m, c.lo, c.hi)
		}
	}
}

// sk401/sk402: what is left of a cut must not flap with the key on. A few
// links in RTO backoff on a quiet path: no re-mark before the 3 s hold.
func TestL591NoFlap(t *testing.T) {
	for name, links := range map[string]func(t int64) []b399Obs{
		"3 of 11 links silent for 0.8 s, again and again": func(t int64) []b399Obs {
			at := t - t%1000
			obs := []b399Obs{{l591C, t - 20, 0}, {l591B, t - 30, 0}}
			for i := 0; i < 11; i++ {
				o := b399Obs{path: l591A, lastRd: at}
				if i < 3 {
					o.pendSn = at + 5
				}
				obs = append(obs, o)
			}
			return obs
		},
		"4 of the 4 links that read lately, 7 quiet ones (l591 G2)": func(t int64) []b399Obs {
			at := t - t%1000
			obs := []b399Obs{{l591C, t - 20, 0}, {l591B, t - 30, 0}}
			for i := 0; i < 11; i++ {
				if i < 4 {
					obs = append(obs, b399Obs{l591A, at, at + 5})
				} else {
					obs = append(obs, b399Obs{l591A, -9000, 0})
				}
			}
			return obs
		},
		"both paths of the IP, 2 of 3 lately read links each (l591 G1)": func(t int64) []b399Obs {
			at := t - t%1000
			obs := []b399Obs{{l591C, t - 20, 0}}
			for _, p := range []string{l591A, l591B} {
				for i := 0; i < 11; i++ {
					switch {
					case i < 2:
						obs = append(obs, b399Obs{p, at, at + 5})
					case i < 3:
						obs = append(obs, b399Obs{p, at, 0})
					default:
						obs = append(obs, b399Obs{p, -9000, 0})
					}
				}
			}
			return obs
		},
		"6 leftovers 2.5 s silent, 2 live links with a gap": func(t int64) []b399Obs {
			at := t - t%1000
			obs := []b399Obs{{l591C, t - 20, 0}, {l591B, t - 30, 0}}
			for i := 0; i < 6; i++ {
				obs = append(obs, b399Obs{l591A, -2500, -2400})
			}
			return append(obs, b399Obs{l591A, at, at + 5}, b399Obs{l591A, at, at + 5})
		},
	} {
		if m := l591Run(true, true, 10_000, links); len(m) != 0 {
			t.Errorf("%s: marks at %v ms", name, m)
		}
	}
}

// l589 D1: a link that came up just before the dark never read anything and
// took every new connection. With the key a first sub leaves it for a link
// that has read; with no such link it stays.
func TestL591NeverReadLinkNotPicked(t *testing.T) {
	setRescue(t, true)
	oN, o5 := l591Never.Load(), l573On.Load()
	defer func() { l591Never.Store(oN); l573On.Store(o5) }()
	l573On.Store(true)
	ls := []*mcLink{newMCLink(capPortTags | capMConn), newMCLink(capPortTags | capMConn), newMCLink(capPortTags | capMConn)}
	ls[0].mtr.path, ls[1].mtr.path, ls[2].mtr.path = l591A, l591C, l591A
	// ls[2]: on the dark path, not marked yet, silent with a write pending
	now := ctrlNow()
	ls[2].mtr.lastRd.Store(now - int64(2*time.Second))
	ls[2].mtr.pendSince.Store(now - int64(1900*time.Millisecond))
	ls[2].mtr.lastWr.Store(now - int64(100*time.Millisecond))
	m := mcManager(ls...)
	m.perLink = 1000
	e := &mconnEdge{lm: m}
	kept := func() {}
	ls[0].mtr.lastRd.Store(0)
	ls[1].mtr.lastRd.Store(ctrlNow())
	l591Never.Store(false)
	if l, _ := e.l573FirstPick(ls[0], kept); l != Link(ls[0]) {
		t.Fatal("key off: moved")
	}
	l591Never.Store(true)
	n := l591Moved.Load()
	for i := uint64(1); i <= 20; i++ { // enough to fill ls[1] past the idle ls[2]
		if l, _ := e.l573FirstPick(ls[0], kept); l != Link(ls[1]) || l591Moved.Load() != n+i {
			t.Fatal("key on: the first sub is on a link that never read, or on a silent one")
		}
	}
	if l, _ := e.l573FirstPick(ls[1], kept); l != Link(ls[1]) {
		t.Fatal("moved off a link that has read")
	}
	ls[1].mtr.lastRd.Store(0)
	ls[2].mtr.lastRd.Store(0)
	if l, _ := e.l573FirstPick(ls[0], kept); l != Link(ls[0]) {
		t.Fatal("no link has read: the pick must stand")
	}
}
