package tou

import (
	"bytes"
	crand "crypto/rand"
	"net/netip"
	"slices"
	"testing"
	"time"
)

func splitPair(t *testing.T) (i, r *link, now time.Time) {
	key := bytes.Repeat([]byte{7}, 32)
	set := func(p *PathConfig) {
		p.Proto, p.UpVia, p.UpTo = "gre", []string{"192.0.2.7", "2001:db8::7", "tcp0"}, "2001:db8::1"
	}
	i, r = mustLink(t, testConf(t, false, true, set), key), mustLink(t, testConf(t, false, false, set), key)
	now = time.Now()
	greUp(t, i, r, now)
	return
}

// A packet from a registered address is taken, the answers never follow it; a
// stranger's, a copy by another way and an altered one are not.
func TestSplitSource(t *testing.T) {
	i, r, now := splitPair(t)
	home := *r.dst.Load()
	p := i.ping(false, now)
	for _, c := range []struct {
		from string
		ok   bool
	}{{"203.0.113.9", false}, {"192.0.2.7", true}, {"192.0.2.7", false}, {"2001:db8::7", false}, {"192.0.2.1", false}} {
		if _, a := r.handle(clone(p), netip.AddrPortFrom(netip.MustParseAddr(c.from), 0), now); (a != nil) != c.ok {
			t.Fatalf("from %s: answered %v", c.from, a != nil)
		}
	}
	if *r.dst.Load() != home || r.cand.Load() != nil {
		t.Fatal("the peer's address moved")
	}
	if r.c.Source.Load() != 1 || r.c.Replay.Load() != 3 {
		t.Fatal(r.c.Source.Load(), r.c.Replay.Load())
	}
	bad := i.ping(false, now)
	bad[40] ^= 1
	if _, a := r.handle(bad, netip.MustParseAddrPort("192.0.2.7:0"), now); a != nil {
		t.Fatal("altered")
	}
	// out of order by two ways
	x, y := i.ping(false, now), i.ping(false, now)
	for _, d := range [][]byte{y, x} {
		if _, a := r.handle(clone(d), netip.MustParseAddrPort("192.0.2.7:0"), now); a == nil {
			t.Fatal("reordered packet refused")
		}
	}
}

// drive runs both ends with a way open when up says so; it returns when the
// initiator moved and to which way.
func drive(i, r *link, from time.Time, d time.Duration, up func(at time.Duration, f From) bool, each func(at time.Duration, cur From)) {
	w := i.ways.Load()
	next := time.Duration(0)
	for at := time.Duration(0); at < d; at += 40 * time.Millisecond {
		now := from.Add(at)
		go func() {}()
		send := func(k int, b []byte) {
			if b == nil {
				return
			}
			if f := w.l[k].addr; up(at, f) {
				if _, a := r.handle(b, r.p.remote, now); a != nil {
					i.handle(a, i.p.remote, now.Add(80*time.Millisecond))
				}
			}
		}
		lt := now.Sub(i.start)
		if at >= next {
			send(w.cur, i.ping(false, now))
			next = at + pingGap(0)
		}
		for _, k := range w.due(lt, i.young(now)) {
			send(k, i.wayPing(k, now))
		}
		w.choose(lt)
		each(at, w.l[w.cur].addr)
	}
}

func TestSplitWays(t *testing.T) {
	i, r, now := splitPair(t)
	own, alt, six, tcp := From{A: netip.MustParseAddr("192.0.2.1")}, From{A: netip.MustParseAddr("192.0.2.7")}, From{A: netip.MustParseAddr("2001:db8::7")}, From{TCP: 1}
	s := time.Second
	up := func(at time.Duration, f From) bool {
		switch f {
		case own: // 3 s, then 6 s now and then; for good from 400 s
			return at < 3*s || at > 100*s && at%(200*s) < 6*s || at > 400*s
		case alt:
			return at < 50*s || at > 150*s
		case six:
			return at < 80*s || at > 150*s
		}
		return true
	}
	var moves []From
	var when []time.Duration
	drive(i, r, now, 520*s, up, func(at time.Duration, c From) {
		if len(moves) == 0 || moves[len(moves)-1] != c {
			moves, when = append(moves, c), append(when, at)
		}
	})
	want := []From{own, alt, six, tcp, alt, own}
	if len(moves) == 7 && moves[4] == six { // both opened at once: the better one a little later
		moves, when = slices.Delete(moves, 4, 5), slices.Delete(when, 4, 5)
	}
	t.Log(moves, when)
	if len(moves) != len(want) {
		t.Fatal(moves)
	}
	for k := range want {
		if moves[k] != want[k] {
			t.Fatal(moves)
		}
	}
	for k, at := range map[int]time.Duration{1: 3 * s, 2: 50 * s, 3: 80 * s} {
		if when[k]-at > 2*s {
			t.Fatalf("move %d took %v", k, when[k]-at)
		}
	}
	if r.c.Sessions.Load() != 1 {
		t.Fatal("a new session")
	}
}

// The path's down leg is shut: no way answers, so none is blamed.
func TestSplitDownLeg(t *testing.T) {
	i, r, now := splitPair(t)
	drive(i, r, now, 60*time.Second, func(at time.Duration, f From) bool { return at < 20*time.Second || at > 30*time.Second }, func(at time.Duration, c From) {
		if c != i.ways.Load().l[0].addr {
			w := i.ways.Load()
			for _, x := range w.l {
				t.Logf("%+v", *x)
			}
			t.Fatal("moved at", at, now.Add(at).Sub(i.start), w.reason)
		}
	})
}

func TestSplitTag(t *testing.T) {
	i, r, now := splitPair(t)
	for range 50 {
		p := i.ping(false, now)
		n := clone(p[:nonceLen])
		if r.tag.put(n); !bytes.Equal(n, p[:nonceLen]) {
			t.Fatal("tags differ")
		}
	}
	other := testConf(t, false, true, func(p *PathConfig) { p.Proto, p.InnerLocal = "gre", "10.77.0.9" })
	if k, _ := newTagKey(bytes.Repeat([]byte{7}, 32), other); k == i.tag {
		t.Fatal("one tag for two pairs")
	}
	var b [nonceLen]byte
	crand.Read(b[:])
	old := clone(b[:])
	(*tagKey)(nil).put(b[:])
	if !bytes.Equal(old, b[:]) {
		t.Fatal("marked")
	}
}

// Pings lost on ways that are shut are not a loss of the way in use: no repair.
func TestSplitNoRepair(t *testing.T) {
	own := From{A: netip.MustParseAddr("192.0.2.1")}
	alt := From{A: netip.MustParseAddr("192.0.2.7")}
	on := 0
	for range 20 {
		i, r, now := splitPair(t)
		drive(i, r, now, 200*time.Second, func(_ time.Duration, f From) bool { return f != own && f != alt }, func(time.Duration, From) {})
		if !i.fec.peer.Load() {
			t.Fatal("the peer said nothing")
		}
		if i.fec.Turns > 0 {
			on++
		}
	}
	if on > 0 {
		t.Errorf("repair on in %d of 20", on)
	}
}
