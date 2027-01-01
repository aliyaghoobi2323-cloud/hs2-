package engine

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
)

// fallSim drives one path once a second, as cmd/hs2 does. loss of a direction:
// %, or -1: nothing gets through (the probe ends after fallTO), -2: only what
// Kharej sends.
type fallSim struct {
	f        DirFall
	now      time.Time
	set, oth float64
	shut     bool
	late     []func()
	lateAt   []time.Time
	changes  []time.Duration // since start
	probes   int
	t0       time.Time
	noConn   bool // Iran parks nothing
}

func newFallSim() *fallSim {
	t := time.Unix(1e9, 0)
	return &fallSim{now: t, t0: t}
}

func (s *fallSim) probe(oth bool) {
	s.probes++
	l, start := s.set, s.now
	if oth {
		l = s.oth
	}
	p, err, d, why := PathProbe{Down: 100, Up: 100, DownRe: uint64(max(l, 0))}, error(nil), time.Second, ""
	if l < 0 {
		err, d = errors.New("timeout"), fallTO
		p.Half = l == -2
	}
	if oth && s.noConn {
		err, d, why = ErrNoDirect, fallTO, ErrNoDirect.Error()
	}
	s.late = append(s.late, func() { s.f.Result(s.now, start, oth, p, err, why) })
	s.lateAt = append(s.lateAt, s.now.Add(d))
}

func (s *fallSim) run(d time.Duration) {
	for end := s.now.Add(d); s.now.Before(end); {
		s.now = s.now.Add(time.Second)
		for i := 0; i < len(s.late); {
			if s.now.Before(s.lateAt[i]) {
				i++
				continue
			}
			s.late[i]()
			s.late, s.lateAt = append(s.late[:i:i], s.late[i+1:]...), append(s.lateAt[:i:i], s.lateAt[i+1:]...)
		}
		s.f.Closed(s.now, s.shut)
		if s.f.Step(s.now) {
			s.changes = append(s.changes, s.now.Sub(s.t0))
		}
		a, b := s.f.Due(s.now)
		if a {
			s.probe(false)
		}
		if b {
			s.probe(true)
		}
	}
}

func TestDirFallFires(t *testing.T) {
	s := newFallSim()
	s.set = -1
	s.run(5 * time.Minute)
	if s.probes > 0 || s.f.On {
		t.Fatal("something ran while the carrier works")
	}
	s.shut = true
	at := s.now.Sub(s.t0)
	s.run(10 * time.Minute)
	if len(s.changes) != 1 || !s.f.On || s.changes[0]-at > 9*time.Second {
		t.Fatalf("on %v, changes %v after %v", s.f.On, s.changes, at)
	}
	s.shut = false // the carrier is back: nothing is probed, and it is remembered
	n := s.probes
	s.run(time.Minute)
	if s.probes != n || !s.f.On {
		t.Fatal("probes with a carrier, or forgotten at once")
	}
	s.run(11 * time.Minute)
	if s.f.On {
		t.Fatal("remembered for ever")
	}
}

// Well, somewhat lossy, or as bad the other way: never.
func TestDirFallStays(t *testing.T) {
	for _, c := range [][2]float64{{0, 0}, {8, 0}, {-1, -1}, {-1, -2}, {20, 8}, {20, 20}} {
		s := newFallSim()
		s.set, s.oth, s.shut = c[0], c[1], true
		s.run(20 * time.Minute)
		if len(s.changes) > 0 {
			t.Errorf("%v: changes %v", c, s.changes)
		}
		if s.probes > 220 {
			t.Errorf("%v: %d probes in 20 min", c, s.probes)
		}
	}
	s := newFallSim()
	s.set, s.noConn, s.shut = -1, true, true
	s.run(5 * time.Minute)
	if len(s.changes) > 0 {
		t.Error("turned to a direction nothing comes from")
	}
	s = newFallSim()
	s.set, s.shut = 30, true
	s.run(time.Minute)
	if !s.f.On {
		t.Error("a clearly lossy direction was kept")
	}
}

func TestDirFallReturns(t *testing.T) {
	s := newFallSim()
	s.set, s.shut = -1, true
	s.run(30 * time.Second)
	s.set = 0
	s.run(20 * time.Second)
	if !s.f.On {
		t.Fatal("left before its time")
	}
	s.run(time.Minute)
	if s.f.On || len(s.changes) != 2 {
		t.Fatalf("still the other way: %v", s.changes)
	}
	// the other way dies and the set one works: at once
	s = newFallSim()
	s.set, s.shut = -1, true
	s.run(15 * time.Second)
	s.set, s.oth = 0, -1
	s.run(40 * time.Second)
	if s.f.On {
		t.Fatal("stayed in a dead direction")
	}
}

// A route that changes its mind every 40 s: fewer and fewer turns.
func TestDirFallNoFlapping(t *testing.T) {
	s := newFallSim()
	s.shut = true
	for i := range 90 { // an hour
		s.set = float64(-(i % 2))
		s.run(40 * time.Second)
	}
	if n := len(s.changes); n > 12 {
		t.Fatalf("%d changes in an hour: %v", n, s.changes)
	}
}

// What Iran parks for an emergency is not a wish for direct; a probe over it
// measures both ways; the hub gives it out once the path is in an emergency.
func TestDirFallHub(t *testing.T) {
	const ip = "127.0.0.1"
	r := newDirectRig(t, "tcp4", ip, false)
	r.mu.Lock()
	r.tg[0].Fall, r.tg[0].Probe = true, true
	r.mu.Unlock()
	dirWait(t, "parked", 9*time.Second, func() bool {
		r.hub.mu.Lock()
		defer r.hub.mu.Unlock()
		p := r.hub.m[ip+">"+ip]
		return p != nil && p.want == dirFall && len(p.q) >= directPark
	})
	if r.hub.Use(ip, ip, true) || r.hub.Wish(ip, ip) != "" || r.hub.SetDir(ip, ip) {
		t.Fatal("parked for an emergency only, and used without one")
	}
	if p, err := r.hub.ProbeDirect(context.Background(), ip, ip, 5*time.Second); err != nil || p.Up == 0 {
		t.Fatalf("probe: %+v %v", p, err)
	}
	select {
	case <-r.served:
		t.Fatal("the probe became a link")
	default:
	}
	r.hub.SetFall(ip, ip, true, true)
	if !r.hub.Use(ip, ip, false) || !r.hub.Use("", ip, false) {
		t.Fatal("not used in an emergency")
	}
	c, err := r.hub.Take(context.Background(), ip, ip, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	r.hub.SetFall(ip, ip, false, false)
	if r.hub.Use(ip, ip, false) {
		t.Fatal("still used")
	}
}

// A path set to direct goes reverse in an emergency; an older Iran side's
// parked connections are not probed.
func TestDirFallOfDirect(t *testing.T) {
	const ip = "127.0.0.1"
	r := newDirectRig(t, "tcp4", ip, false)
	dirWait(t, "parked", 5*time.Second, func() bool { return r.hub.parkedN() == directPark })
	if _, err := r.hub.ProbeDirect(context.Background(), ip, ip, 300*time.Millisecond); !errors.Is(err, ErrNoDirect) {
		t.Fatalf("probed an older side: %v", err)
	}
	r.hub.SetFall(ip, ip, true, false)
	if d, _ := r.hub.Current(ip, ip); d || r.hub.Use(ip, ip, false) {
		t.Fatal("still direct")
	}
	r.hub.SetFall(ip, ip, false, false)
	if !r.hub.Use(ip, ip, false) {
		t.Fatal("not direct again")
	}
}

// Iran: what it held against the path in the old direction is forgotten with
// the first direct link of the emergency, and the old links count no more; a
// reverse link made later is the way back.
func TestDirFallEdgeAfresh(t *testing.T) {
	defer func(f func(string) (bool, bool)) { LBUDPWant = f }(LBUDPWant)
	LBUDPWant = func(string) (bool, bool) { return false, true }
	const k = "192.0.2.4>198.51.100.1"
	m := &LinkManager{steer: newSteerState()}
	old := &managedLink{id: 1, link: &fakeLink{alive: true}, mtr: &linkMeter{path: k}}
	m.links = []*managedLink{old}
	now := time.Now()
	m.turnTickLocked(now)
	m.steer.judge.path(k).cut = true
	m.steer.p61 = &p61Edge{p: map[string]*p61Path{k: {sus: true, known: true, flight: p61Flight}}}
	dir := &managedLink{id: 2, link: &fakeLink{alive: true}, mtr: &linkMeter{path: k, direct: true}}
	m.links = append(m.links, dir)
	m.turnTickLocked(now)
	if q := m.steer.judge.p[k]; q == nil || !q.cut || len(ownLinksOf([]*managedLink{old})) != 1 {
		t.Fatal("a direct link of a path that is not in an emergency")
	}
	fallParked.Store(k, now)
	defer fallParked.Delete(k)
	m.turnTickLocked(now)
	if q := m.steer.judge.p[k]; q != nil {
		t.Fatalf("the old direction still judges: %+v", q)
	}
	if p := m.steer.p61.p[k]; !p.sus || !p.doubt || p.flight != 0 {
		t.Fatalf("the path test waits for those on dead links: %+v", p)
	}
	if len(ownLinksOf([]*managedLink{old, dir})) != 1 {
		t.Fatal("links of the old direction still count")
	}
	back := &managedLink{id: 3, link: &fakeLink{alive: true}, mtr: &linkMeter{path: k}}
	m.links = append(m.links, back)
	m.turnTickLocked(now)
	if wrongCarrier(back.mtr) {
		t.Fatal("the way back is turned away")
	}
}

// Kharej: links of the direction that was left are not the path's own.
func TestDirFallBalancer(t *testing.T) {
	ps := []LBPath{{Local: "k", Remote: "a", Addr: "a:1", Weight: 50, Primary: true}, {Local: "k", Remote: "b", Addr: "b:1", Weight: 50}}
	b := busyLB(t, ps, 0)
	for range 20 {
		j, probe := b.acquire()
		k := new(int)
		b.result(j, probe, k, nil)
		b.attach(k, lbHooks{retire: func() bool { return false }, mtr: &linkMeter{path: b.paths[j].Name()}})
	}
	own := func() int { b.mu.Lock(); defer b.mu.Unlock(); return b.ownLinksLocked(1) }
	n := own()
	if n == 0 {
		t.Fatal("no links to start with")
	}
	if old := b.DirTurned(ps[1].Name(), true); old == 0 || own() != 0 {
		t.Fatalf("%d of %d old, %d own", old, n, own())
	}
	b.SetCarrier(ps[1].Name(), true, true) // GRE is back, and closes again
	b.SetCarrier(ps[1].Name(), false)
	if own() != n {
		t.Fatal("still told apart after the carrier came back")
	}
}

// A probe on a path that swallows what this side sends ends at its time, not
// 5 s later with the TLS goodbye.
func TestProbeEndsInTime(t *testing.T) {
	const ip = "127.0.0.1"
	ln, err := net.Listen("tcp4", ip+":0")
	if err != nil {
		t.Skip(err)
	}
	defer ln.Close()
	key := make([]byte, 32)
	srv := directTestServer(t, key)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		c.(*net.TCPConn).SetReadBuffer(4 << 10)
		srv.Handle(context.Background(), c, func(car *tlscarrier.Carrier) { // and it reads no more
			time.Sleep(12 * time.Second)
			car.Close()
		})
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	_, err = ProbePath(ctx, func() (*tlscarrier.Carrier, error) {
		c, err := tlscarrier.DialPathFront(context.Background(), tlscarrier.DialPath{Addr: ln.Addr().String(), SNI: "k.example.com", Key: key})
		if err == nil {
			c.TCPConn().SetWriteBuffer(4 << 10)
		}
		return c, err
	})
	if el := time.Since(start); err == nil || el > 3*time.Second {
		t.Fatalf("%v after %v", err, el)
	}
}
