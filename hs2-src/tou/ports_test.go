package tou

import (
	"math/rand"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"
)

// portNet: two links over a route that limits UDP by destination port, in
// virtual time. Every port but the free ones shares one small bucket, or none
// gets through.
type portNet struct {
	t      *testing.T
	i, r   *link
	now    time.Time
	free   []uint16
	rate   float64 // bytes a second all others share
	tokens float64
	shut   []uint16
	down   bool // the limit counts on the way back too
	load   int  // data packets a second from i
	rtt    time.Duration
	wire   []flying
	from   uint16 // where r sends from
	moves  []uint16
	rnd    *rand.Rand
	probes int
	got    int // data that came
	sent   int
}

type flying struct {
	at   time.Time
	b    []byte
	port uint16
	back bool
}

func newPortNet(t *testing.T, alts ...uint16) *portNet {
	n := &portNet{t: t, now: time.Now(), rtt: 76 * time.Millisecond, rate: 250e3, rnd: rand.New(rand.NewSource(1))}
	n.i = mustLink(t, testConf(t, false, true, func(p *PathConfig) { p.AltPorts = alts }), testKey)
	n.r = mustLink(t, testConf(t, false, false, func(p *PathConfig) { p.AltPorts = alts }), testKey)
	connect(t, n.i, n.r, n.now)
	n.i.setAltPorts(alts, n.now)
	n.from = n.i.p.remote.Port()
	return n
}

func (n *portNet) put(b []byte, port uint16, back bool) {
	if b == nil || slices.Contains(n.shut, port) {
		return
	}
	if (!back || n.down) && !slices.Contains(n.free, port) {
		if n.tokens < float64(len(b)) {
			return
		}
		n.tokens -= float64(len(b))
	}
	n.wire = append(n.wire, flying{n.now.Add(n.rtt / 2), b, port, back})
}

func (n *portNet) run(d time.Duration) {
	w := n.i.ports.Load()
	var ping time.Time
	owe := 0.0
	for end := n.now.Add(d); n.now.Before(end); {
		const step = 5 * time.Millisecond
		n.now = n.now.Add(step)
		n.tokens = min(n.rate/10, n.tokens+n.rate*step.Seconds())
		for len(n.wire) > 0 && !n.wire[0].at.After(n.now) {
			x := n.wire[0]
			n.wire = n.wire[1:]
			a := n.i.p.remote
			if x.back {
				n.i.handle(x.b, addrPort(a, x.port), n.now)
				continue
			}
			f := n.r.fresh
			in, rep := n.r.handle(x.b, n.i.p.local, n.now)
			if n.r.fresh != f {
				n.from = x.port
			}
			if in != nil {
				n.got++
			}
			n.put(rep, x.port, true)
		}
		port := n.i.dst.Load().Port()
		for owe += float64(n.load) * step.Seconds(); owe >= 1; owe-- {
			n.sent++
			n.put(dataMsg(n.i, tcpPkt("10.77.0.1", "10.77.0.2", 50000, 443, 1200), n.now), port, false)
			n.i.c.TxPkts.Add(1)
			n.put(dataMsg(n.r, tcpPkt("10.77.0.2", "10.77.0.1", 443, 50000, 100), n.now), n.from, true)
		}
		if n.now.UnixMilli()/5%8 != 0 {
			continue
		}
		if hurry, _ := n.i.hurry(n.now); hurry || n.now.After(ping) {
			n.put(n.i.ping(false, n.now), port, false)
			ping = n.now.Add(450 * time.Millisecond)
		}
		out, moved := w.tend(n.now.Sub(n.i.start), n.i.trouble(n.now))
		for _, k := range out {
			n.probes++
			n.put(n.i.probePkt(k, n.now), w.l[k].n, false)
		}
		if moved {
			n.moves = append(n.moves, w.port())
			n.i.toPort(w.port())
		}
	}
}

func TestPortsLimitShowsUnderLoad(t *testing.T) {
	n := newPortNet(t, 7002, 7003, 7004, 7005)
	n.free = []uint16{7004}
	n.load = 20
	n.run(40 * time.Second)
	if len(n.moves) != 0 {
		t.Fatal("moved with nothing lost", n.moves)
	}
	n.load = 1500 // 15 Mbit/s into 2
	n.run(25 * time.Second)
	if len(n.moves) != 1 || n.moves[0] != 7004 || n.i.dst.Load().Port() != 7004 || n.from != 7004 {
		t.Fatal(n.moves, n.i.dst.Load(), n.from)
	}
	n.got, n.sent = 0, 0
	n.run(5 * time.Minute)
	if len(n.moves) != 1 || n.got < n.sent*99/100 || n.r.c.Sessions.Load() != 1 || n.i.c.Sessions.Load() != 1 {
		t.Fatal(n.moves, n.got, n.sent)
	}
	ps, _, _ := n.i.ports.Load().status(n.now.Sub(n.i.start))
	s := PortsText(ps)
	if !strings.HasPrefix(s, "UDP port 7004 in use (loss 0%), 7001 (loss ") || !strings.Contains(s, "left for its loss, not again for") {
		t.Fatal(s)
	}
	// that one is limited in turn and another is free: it goes there, not back
	n.free = []uint16{7002}
	n.run(40 * time.Second)
	if len(n.moves) != 2 || n.moves[1] != 7002 {
		t.Fatal(n.moves)
	}
}

// A port that stops passing is left within about a second.
func TestPortsShut(t *testing.T) {
	n := newPortNet(t, 7002, 7003)
	n.free = []uint16{7001, 7002, 7003}
	n.load = 200
	n.run(30 * time.Second)
	n.shut = []uint16{7001, 7002}
	n.run(1200 * time.Millisecond)
	if len(n.moves) != 1 || n.moves[0] != 7003 {
		t.Fatal(n.moves)
	}
	if s := n.i.status(n.now.Add(0)); s.State != "up" || s.UDPPorts == nil {
		t.Fatal(s.State)
	}
}

// All limited alike, or all losing alike at random: it stays, and the tests get rare.
func TestPortsNothingBetter(t *testing.T) {
	n := newPortNet(t, 7002, 7003, 7004)
	n.load = 1500
	n.run(20 * time.Minute)
	if len(n.moves) > 1 {
		t.Error("limited alike:", n.moves)
	}
	if n.probes > 6000 {
		t.Error("tests:", n.probes)
	}
	t.Log("test packets in 20 min:", n.probes)
}

// The limit on the way back only: the answers and the data from Kharej show it.
func TestPortsWayBack(t *testing.T) {
	n := newPortNet(t, 7002, 7003)
	n.free, n.down, n.rate = []uint16{7003}, true, 30e3
	n.load = 300
	n.run(40 * time.Second)
	if len(n.moves) != 1 || n.moves[0] != 7003 {
		t.Fatal(n.moves)
	}
}

// Test packets: a replay, a stranger's and the other side's get no answer, and
// the session counts none of them.
func TestPortsProbeSecrecy(t *testing.T) {
	n := newPortNet(t, 7002)
	top, rx := n.r.win.top, n.r.h.rxCount.Load()
	b := n.i.probePkt(1, n.now)
	c := clone(b)
	_, rep := n.r.handle(b, n.i.p.local, n.now)
	if rep == nil || len(rep) != len(c) {
		t.Fatal("no answer of the same size")
	}
	if _, rep := n.r.handle(clone(c), n.i.p.local, n.now); rep != nil {
		t.Fatal("a replay is answered")
	}
	c[len(c)-1] ^= 1
	if _, rep := n.r.handle(c, n.i.p.local, n.now); rep != nil {
		t.Fatal("an altered one is answered")
	}
	if _, rep := n.i.handle(rep, n.i.p.remote, n.now); rep != nil {
		t.Fatal("an answer is answered")
	}
	if n.r.win.top != top || n.r.h.rxCount.Load() != rx {
		t.Fatal("counted in the session")
	}
}

// A live change of the list keeps the port in use unless it was taken out.
func TestPortsSet(t *testing.T) {
	n := newPortNet(t, 7002, 7003)
	w := n.i.ports.Load()
	w.came(7003, 0)
	n.i.setAltPorts([]uint16{7003, 7009}, n.now)
	if w.port() != 7003 || n.i.dst.Load().Port() != 7003 {
		t.Fatal(w.port())
	}
	n.i.setAltPorts([]uint16{7009}, n.now)
	if w.port() != 7001 || n.i.dst.Load().Port() != 7001 {
		t.Fatal(w.port())
	}
	for _, bad := range [][]uint16{{0}, {7001}, {7002, 7002}, {1, 2, 3, 4, 5, 6, 8, 9}} {
		p := *testConf(t, false, true, nil)
		if p.AltPorts = bad; p.check() == nil {
			t.Error("accepted", bad)
		}
	}
}

func addrPort(a netip.AddrPort, n uint16) netip.AddrPort { return netip.AddrPortFrom(a.Addr(), n) }

// A process there that knows no tests: nothing is concluded, and hardly anything sent.
func TestPortsPeerWithoutTests(t *testing.T) {
	n := newPortNet(t, 7002, 7003)
	n.free = []uint16{7001, 7002, 7003}
	w, sent := n.i.ports.Load(), 0
	for now := time.Duration(0); now < 9*time.Minute; now += 40 * time.Millisecond {
		out, moved := w.tend(now, trouble{loss: 10, rtt: n.rtt})
		if sent += len(out); moved {
			t.Fatal("moved")
		}
	}
	if sent > 300 {
		t.Fatal("tests sent:", sent)
	}
	if ps, _, _ := w.status(9 * time.Minute); ps[0].Loss != -1 {
		t.Fatalf("%+v", ps)
	}
}
