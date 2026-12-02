package engine

import (
	"strings"
	"testing"
	"time"
)

func withL500(t *testing.T, on bool) {
	t.Helper()
	o, r := l500PingSil.Load(), rescueOn.Load()
	l500PingSil.Store(on)
	rescueOn.Store(true)
	t.Cleanup(func() { l500PingSil.Store(o); rescueOn.Store(r) })
}

// TestL500PingSil: an Iran IP whose links all have a control ping unanswered
// (nothing read since) is cut together at once on the edge, even with a fresh
// dialing-side report that still reads it clean; not with the key off, not
// when only some links of each path are silent (FAULT=links), not for idle
// healthy links (pings answered), not for a busy link whose ping only queued
// (it reads), and not when every path is silent.
func TestL500PingSil(t *testing.T) {
	withAuto2(t)
	paths := []string{"a>x", "a>x", "a>y", "a>y", "b>x", "b>x", "b>y", "b>y", "c>x", "c>x", "c>y", "c>y"}
	// mode per link index: 's' silent, 'q' ping old but read since, 'i' idle answered
	run := func(on bool, mode func(i int, p string) byte) (map[string]bool, string) {
		withL500(t, on)
		m, ls := pathLinks(paths...)
		m.steer = newSteerState()
		now := time.Unix(1000, 0)
		var logs []string
		for tick := 0; tick < 3; tick++ {
			nc := ctrlNow()
			for i, l := range ls {
				l.mtr.peerSeen.Store(true)
				switch mode(i, paths[i]) {
				case 's':
					l.mtr.ctrlWait.Store(nc - int64(3*time.Second))
					l.mtr.lastRd.Store(nc - int64(4*time.Second))
				case 'q':
					l.mtr.ctrlWait.Store(nc - int64(3*time.Second))
					l.mtr.lastRd.Store(nc - int64(100*time.Millisecond))
				default:
					l.mtr.ctrlWait.Store(0)
					l.mtr.ctrlAnsweredSent.Store(nc - int64(time.Second))
				}
			}
			m.mu.Lock()
			st := m.steer
			r := LBReport{Auto: true, Auto2: true, At: now}
			for _, p := range []string{"a>x", "a>y", "b>x", "b>y", "c>x", "c>y"} {
				l, re := pathIPs(p)
				r.Paths = append(r.Paths, LBPeerPath{Local: re, Remote: l, EffPct: 16, Factor: 1, RawPct: 0.2, raw: true})
			}
			st.rep = &r
			m.steerTickLocked(now, 2*time.Second)
			logs = append(logs, st.takeLogs()...)
			m.mu.Unlock()
			now = now.Add(2 * time.Second)
		}
		cut := map[string]bool{}
		for k, q := range m.steer.judge.p {
			if q.cut {
				cut[k] = true
			}
		}
		return cut, strings.Join(logs, "\n")
	}
	ipA := func(i int, p string) byte {
		if strings.HasPrefix(p, "a>") {
			return 's'
		}
		return 'i'
	}
	if c, _ := run(false, ipA); len(c) != 0 {
		t.Fatalf("key off: cut %v", c)
	}
	c, lg := run(true, ipA)
	if !c["a>x"] || !c["a>y"] || len(c) != 2 {
		t.Fatalf("key on, IP a dead: cut %v\n%s", c, lg)
	}
	if !strings.Contains(lg, "IP a ping-silent on every") || !strings.Contains(lg, "cut together") {
		t.Fatalf("no IP line:\n%s", lg)
	}
	// FAULT=links: one link of every path silent
	if c, lg := run(true, func(i int, p string) byte {
		if i%2 == 0 {
			return 's'
		}
		return 'i'
	}); len(c) != 0 {
		t.Fatalf("partial link fault cut %v\n%s", c, lg)
	}
	// busy links of a: ping queued, but they read
	if c, _ := run(true, func(i int, p string) byte {
		if strings.HasPrefix(p, "a>") {
			return 'q'
		}
		return 'i'
	}); len(c) != 0 {
		t.Fatalf("busy reading links cut %v", c)
	}
	// every path silent: no comparison, no cut
	if c, _ := run(true, func(int, string) byte { return 's' }); len(c) != 0 {
		t.Fatalf("all silent cut %v", c)
	}
	// a Kharej IP dead (every path to y): cut, the Kharej-side line
	c, lg = run(true, func(i int, p string) byte {
		if strings.HasSuffix(p, ">y") {
			return 's'
		}
		return 'i'
	})
	if len(c) != 3 || !c["a>y"] || !c["b>y"] || !c["c>y"] {
		t.Fatalf("kharej y dead: cut %v\n%s", c, lg)
	}
}
