package tou

import (
	"bytes"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Two paths on one Kharej socket: each datagram reaches its own path, also
// when both come from one address, and a stranger's reaches none.
func TestSharedSocket(t *testing.T) {
	now := time.Now()
	mk := func(n, port int) (*link, *runner) {
		in := func(p *PathConfig) {
			ini, res := fmt.Sprintf("198.18.0.%d", 2*n), fmt.Sprintf("198.18.0.%d", 2*n+1)
			if p.InnerLocal, p.InnerPeer = ini, res; !p.Initiate {
				p.InnerLocal, p.InnerPeer, p.Remote = res, ini, "192.0.2.1:0"
			} else {
				p.Local = fmt.Sprintf("192.0.2.1:%d", port)
			}
		}
		return mustLink(t, testConf(t, false, true, in), testKey), &runner{link: mustLink(t, testConf(t, false, false, in), testKey)}
	}
	a, ra := mk(1, 5001)
	b, rb := mk(2, 5002)
	s := &usock{known: map[netip.AddrPort]*runner{}}
	s.rs.Store(&[]*runner{ra, rb})
	var small [helloMax]byte
	for _, x := range []struct {
		l *link
		r *runner
	}{{a, ra}, {b, rb}} {
		m := x.l.hello(0, now)
		for i := 0; i < 3 && m != nil; i++ {
			r, _, reply := s.route(m, x.l.p.local, now, &small)
			if r != x.r {
				t.Fatal("hello to the wrong path")
			}
			m = nil
			if reply != nil {
				_, m = x.l.handle(clone(reply), x.l.p.remote, now)
			}
		}
		if x.r.cur.Load() == nil || x.l.cur.Load() == nil {
			t.Fatal("no session")
		}
	}
	for _, x := range []struct {
		l *link
		r *runner
	}{{b, rb}, {a, ra}} {
		if r, _, reply := s.route(x.l.ping(true, now), x.l.p.local, now, &small); r != x.r || reply == nil {
			t.Fatal("full-size ping lost")
		}
	}
	moved := netip.MustParseAddrPort("192.0.2.1:6000") // the NAT gave a a new port
	if r, _, reply := s.route(a.ping(false, now), moved, now, &small); r != ra || reply == nil {
		t.Fatal("a new port is not answered")
	}
	m, to := ra.probeMove(now)
	if m == nil || *to != moved {
		t.Fatal("the new port is not asked")
	}
	_, pong := a.handle(clone(m), ra.p.local, now)
	if s.route(pong, moved, now, &small); *ra.dst.Load() != moved {
		t.Fatal("a new port is not learned")
	}
	if r, _, reply := s.route(bytes.Repeat([]byte{1}, 100), netip.MustParseAddrPort("192.0.2.1:7777"), now, &small); r != nil || reply != nil {
		t.Fatal("junk routed")
	}
}

// A clock more than max_skew off: the refusing side says so, until the session
// comes up.
func TestClockOffShown(t *testing.T) {
	i, r := mustLink(t, testConf(t, false, true, nil), testKey), mustLink(t, testConf(t, false, false, nil), testKey)
	now := time.Now()
	if _, rep := r.handle(i.hello(0, now.Add(-time.Hour)), i.p.local, now); rep != nil {
		t.Fatal("answered")
	}
	if s := r.status(now); s.ClockOff < 3590 || s.ClockOff > 3610 || s.Counters["clock_refused"] != 1 {
		t.Fatalf("%+v", s)
	}
	connect(t, i, r, now)
	if s := r.status(now); s.ClockOff != 0 {
		t.Fatal("still shown")
	}
}

// Another key in the hs2 config the carrier's file names is seen.
func TestNewKey(t *testing.T) {
	d := t.TempDir()
	put := func(k string) {
		if err := os.WriteFile(filepath.Join(d, "hs2.json"), []byte(`{"shared_key":"`+k+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put(strings.Repeat("ab", 32))
	c := &Config{HS2Config: filepath.Join(d, "hs2.json")}
	have, err := c.key(d)
	if err != nil || c.newKey(filepath.Join(d, "x.json"), have) {
		t.Fatal("same key", err)
	}
	put(strings.Repeat("cd", 32))
	if !c.newKey(filepath.Join(d, "x.json"), have) {
		t.Fatal("not seen")
	}
	put("")
	if c.newKey(filepath.Join(d, "x.json"), have) {
		t.Fatal("an unreadable key taken for a new one")
	}
}
