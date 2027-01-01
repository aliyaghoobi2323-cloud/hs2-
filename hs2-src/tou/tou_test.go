package tou

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var testKey = bytes.Repeat([]byte{7}, 32)

func testConf(t testing.TB, v6, initiate bool, edit func(*PathConfig)) *PathConfig {
	t.Helper()
	a, b := "192.0.2.1:7000", "192.0.2.2:7001"
	if v6 {
		a, b = "[2001:db8::1]:7000", "[2001:db8::2]:7001"
	}
	p := PathConfig{Name: "p1", Tun: "tou1", Initiate: true, Local: a, Remote: b, InnerLocal: "10.77.0.1", InnerPeer: "10.77.0.2", Ports: []uint16{443}}
	if !initiate {
		p.Initiate, p.Serve = false, true
		p.Local, p.Remote, p.InnerLocal, p.InnerPeer = p.Remote, p.Local, p.InnerPeer, p.InnerLocal
	}
	if edit != nil {
		edit(&p)
	}
	if err := p.check(); err != nil {
		t.Fatal(err)
	}
	return &p
}

func mustLink(t testing.TB, p *PathConfig, key []byte) *link {
	t.Helper()
	l, err := newLink(p, key)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func clone(b []byte) []byte { return append([]byte(nil), b...) }

// connect runs the hello exchange, i initiating.
func connect(t testing.TB, i, r *link, now time.Time) {
	t.Helper()
	m, src, dst := i.hello(0, now), i, r
	for n := 0; m != nil; n++ {
		if n > 6 {
			t.Fatal("hellos never end")
		}
		_, m = dst.handle(m, src.p.local, now)
		src, dst = dst, src
	}
	if i.cur.Load() == nil || r.cur.Load() == nil || i.cur.Load().peer != r.sess.Load() || r.cur.Load().peer != i.sess.Load() {
		t.Fatal("no session")
	}
	if *r.dst.Load() != i.p.local {
		t.Fatal("responder's peer address", r.dst.Load())
	}
}

func pair(t testing.TB, v6 bool) (i, r *link) {
	i, r = mustLink(t, testConf(t, v6, true, nil), testKey), mustLink(t, testConf(t, v6, false, nil), testKey)
	connect(t, i, r, time.Now())
	return
}

func tcpPkt(src, dst string, sport, dport uint16, n int) []byte {
	b := make([]byte, n)
	b[0], b[8], b[9], b[32] = 0x45, 64, 6, 0x50
	binary.BigEndian.PutUint16(b[2:], uint16(n))
	s, d := netip.MustParseAddr(src).As4(), netip.MustParseAddr(dst).As4()
	copy(b[12:], s[:])
	copy(b[16:], d[:])
	binary.BigEndian.PutUint16(b[20:], sport)
	binary.BigEndian.PutUint16(b[22:], dport)
	for i := 40; i < n; i++ {
		b[i] = byte(i)
	}
	return b
}

func dataMsg(l *link, inner []byte, now time.Time) []byte {
	p := new(pkt)
	p.n = copy(p.buf[nonceLen+hdrLen:], inner)
	nonce := make([]byte, nonceLen)
	binary.BigEndian.PutUint64(nonce, l.ctr.Load()+1)
	return clone(l.sealData(p, l.cur.Load(), nonce, l.ms(now)))
}

func TestRoundTrip(t *testing.T) {
	for _, v6 := range []bool{false, true} {
		i, r := pair(t, v6)
		now := time.Now()
		for n := 40; n <= i.p.innerMTU; n++ {
			in := tcpPkt("10.77.0.1", "10.77.0.2", 50000, 443, n)
			m := dataMsg(i, in, now)
			if len(m)+i.p.outerIPUDPSize > i.p.OuterMTU {
				t.Fatalf("v6=%v n=%d: outer %d", v6, n, len(m)+i.p.outerIPUDPSize)
			}
			out, rep := r.handle(m, i.p.local, now)
			if !bytes.Equal(out, in) || rep != nil {
				t.Fatalf("v6=%v n=%d", v6, n)
			}
			back := tcpPkt("10.77.0.2", "10.77.0.1", 443, 50000, n)
			if out, _ := i.handle(dataMsg(r, back, now), r.p.local, now); !bytes.Equal(out, back) {
				t.Fatalf("back v6=%v n=%d", v6, n)
			}
		}
		full := i.ping(true, now)
		if len(full)+i.p.outerIPUDPSize != i.p.OuterMTU {
			t.Fatal("full ping", len(full))
		}
		_, pong := r.handle(full, i.p.local, now)
		i.handle(pong, r.p.local, now.Add(40*time.Millisecond))
		s := i.status(now.Add(50 * time.Millisecond))
		if s.State != "up" || !s.MTUOK || !s.Usable || s.RTTMs < 39 || s.RTTMs > 41 {
			t.Fatalf("%+v", s)
		}
		if s := i.status(now.Add(5 * time.Second)); s.State != "down" || s.Usable {
			t.Fatalf("%+v", s)
		}
	}
}

// silentRefuse: r must not deliver, answer, or change its peer.
func silentRefuse(t *testing.T, r *link, m []byte, from netip.AddrPort, now time.Time, what string) {
	t.Helper()
	e, d := r.cur.Load(), *r.dst.Load()
	if in, rep := r.handle(clone(m), from, now); in != nil || rep != nil {
		t.Fatalf("%s: accepted or answered", what)
	}
	if r.cur.Load() != e || *r.dst.Load() != d {
		t.Fatalf("%s: changed the peer", what)
	}
}

func TestRefuse(t *testing.T) {
	i, r := pair(t, false)
	now := time.Now()
	other := netip.AddrPortFrom(i.p.local.Addr(), 9999)
	good := dataMsg(i, tcpPkt("10.77.0.1", "10.77.0.2", 50000, 443, 100), now)

	for k := range good {
		b := clone(good)
		b[k] ^= 1
		silentRefuse(t, r, b, other, now, fmt.Sprint("altered byte ", k))
	}
	for k := 0; k < len(good); k++ {
		silentRefuse(t, r, good[:k], other, now, "cut short")
	}
	if n := r.c.Bad.Load(); n != uint64(2*len(good)) {
		t.Fatal("bad", n)
	}
	silentRefuse(t, r, good, netip.MustParseAddrPort("192.0.2.9:7000"), now, "another address")
	silentRefuse(t, i, good, r.p.local, now, "our own packet reflected")
	if in, _ := r.handle(clone(good), i.p.local, now); in == nil {
		t.Fatal("good packet refused")
	}
	silentRefuse(t, r, good, other, now, "replay")
	if r.c.Replay.Load() != 1 || r.c.Source.Load() != 1 {
		t.Fatal("counters")
	}

	// a good packet from a new port of the peer moves the address once the
	// peer answered there, an older one does not
	a, b := dataMsg(i, tcpPkt("10.77.0.1", "10.77.0.2", 50000, 443, 100), now), dataMsg(i, tcpPkt("10.77.0.1", "10.77.0.2", 50000, 443, 100), now)
	r.handle(b, other, now)
	m, to := r.probeMove(now)
	if *r.dst.Load() == other || m == nil || *to != other {
		t.Fatal("port taken unproven")
	}
	_, pong := i.handle(clone(m), r.p.local, now)
	r.handle(pong, other, now)
	if *r.dst.Load() != other {
		t.Fatal("port not learned")
	}
	if in, _ := r.handle(a, i.p.local, now); in == nil || *r.dst.Load() != other {
		t.Fatal("late packet")
	}

	// held back 20 s while others got through
	old := dataMsg(i, tcpPkt("10.77.0.1", "10.77.0.2", 50000, 443, 100), now)
	silentRefuse(t, r, old, i.p.local, now.Add(20*time.Second), "stale")
	if r.c.Stale.Load() != 1 {
		t.Fatal("stale counter")
	}

	// wrong key
	w := mustLink(t, testConf(t, false, true, nil), bytes.Repeat([]byte{8}, 32))
	silentRefuse(t, r, w.hello(0, now), i.p.local, now, "hello with a wrong key")
	we := *i.cur.Load() // the session with w's own key
	we.tx = w.k.tx
	w.cur.Store(&we)
	silentRefuse(t, r, dataMsg(w, tcpPkt("10.77.0.1", "10.77.0.2", 50000, 443, 100), now), i.p.local, now, "data with a wrong key")
	// same key, another path
	x := mustLink(t, testConf(t, false, true, func(p *PathConfig) { p.InnerLocal = "10.77.0.5" }), testKey)
	silentRefuse(t, r, x.hello(0, now), i.p.local, now, "hello of another path")
}

func TestHelloReplayAndRestart(t *testing.T) {
	ic, rc := testConf(t, false, true, nil), testConf(t, false, false, nil)
	now := time.Now()
	i, r := mustLink(t, ic, testKey), mustLink(t, rc, testKey)
	h1 := i.hello(0, now)
	_, a1 := r.handle(clone(h1), ic.local, now)
	if a1 == nil || r.cur.Load() != nil {
		t.Fatal("first hello: an answer and no session yet")
	}
	_, h2 := i.handle(a1, rc.local, now)
	if _, m := r.handle(clone(h2), ic.local, now); m == nil || r.cur.Load() == nil {
		t.Fatal("no session")
	}
	data := dataMsg(i, tcpPkt("10.77.0.1", "10.77.0.2", 5, 443, 60), now)
	r.handle(clone(data), ic.local, now)
	silentRefuse(t, r, h1, ic.local, now, "hello replay")
	silentRefuse(t, r, h2, ic.local, now, "echo replay")

	// the initiator restarts: a new session, and nothing old counts again
	late := i.hello(r.sess.Load(), now) // recorded, never delivered
	i2 := mustLink(t, ic, testKey)
	connect(t, i2, r, now)
	silentRefuse(t, r, data, ic.local, now, "data of the old session")
	silentRefuse(t, r, late, ic.local, now, "undelivered hello of the old session")

	// the responder restarts: a recorded hello may be answered once, but
	// takes no session; the live peer then comes back by itself
	r2 := mustLink(t, rc, testKey)
	r2.handle(clone(h2), ic.local, now)
	if r2.cur.Load() != nil || r2.dst.Load() != nil {
		t.Fatal("a recorded hello took the session")
	}
	if in, rep := r2.handle(clone(h2), ic.local, now); in != nil || rep != nil {
		t.Fatal("answered twice")
	}
	connect(t, i2, r2, now)
	// too far-off clock
	silentRefuse(t, r2, i2.hello(0, now.Add(-time.Hour)), ic.local, now, "old hello")
}

func TestInnerFilter(t *testing.T) {
	i, r := pair(t, false)
	now := time.Now()
	ok := func() []byte { return tcpPkt("10.77.0.1", "10.77.0.2", 50000, 443, 100) }
	mod := func(f func(b []byte)) []byte { b := ok(); f(b); return b }
	for name, b := range map[string][]byte{
		"other destination": tcpPkt("10.77.0.1", "10.0.0.9", 50000, 443, 100),
		"other source":      tcpPkt("10.9.0.1", "10.77.0.2", 50000, 443, 100),
		"other port":        tcpPkt("10.77.0.1", "10.77.0.2", 50000, 22, 100),
		"from the port":     tcpPkt("10.77.0.1", "10.77.0.2", 443, 22, 100),
		"udp":               mod(func(b []byte) { b[9] = 17 }),
		"icmp":              mod(func(b []byte) { b[9] = 1 }),
		"fragment":          mod(func(b []byte) { b[6] = 0x20 }),
		"later fragment":    mod(func(b []byte) { b[7] = 1 }),
		"ipv6":              mod(func(b []byte) { b[0] = 0x60 }),
		"bad header length": mod(func(b []byte) { b[0] = 0x4f; b = b[:40] }),
		"length mismatch":   mod(func(b []byte) { b[3]++ }),
		"short":             ok()[:39],
	} {
		if name == "bad header length" {
			b = b[:60]
			binary.BigEndian.PutUint16(b[2:], 60)
		}
		if in, _ := r.handle(dataMsg(i, b, now), i.p.local, now); in != nil {
			t.Errorf("%s delivered", name)
		}
	}
	if r.c.InnerRefuse.Load() != 12 {
		t.Fatal(r.c.InnerRefuse.Load())
	}
	if in, _ := r.handle(dataMsg(i, ok(), now), i.p.local, now); in == nil {
		t.Fatal("good refused")
	}
}

// a direct path: the side where hs2 listens is not the one that starts, or it
// is; both ways round work.
func TestInitiatorServes(t *testing.T) {
	i := mustLink(t, testConf(t, false, true, func(p *PathConfig) { p.Serve = true }), testKey)
	r := mustLink(t, testConf(t, false, false, func(p *PathConfig) { p.Serve = false }), testKey)
	now := time.Now()
	connect(t, i, r, now)
	in := tcpPkt("10.77.0.2", "10.77.0.1", 50000, 443, 100)
	if out, _ := i.handle(dataMsg(r, in, now), r.p.local, now); !bytes.Equal(out, in) {
		t.Fatal("to the listener")
	}
	silentRefuse(t, i, dataMsg(r, tcpPkt("10.77.0.2", "10.77.0.1", 443, 22, 100), now), r.p.local, now, "to another port")
}

func TestWindow(t *testing.T) {
	var w window
	seen := map[uint64]bool{}
	for _, c := range []uint64{1, 3, 2, 2, 100, 64, 65, 64, 20000, 3617, 3616, 3617, 20000, 90000, 90000 - windowBits + 1, 90000 - windowBits, 0} {
		want := c != 0 && !seen[c] && c+windowBits > w.top
		if w.ok(c) != want {
			t.Fatalf("counter %d: want %v", c, want)
		}
		if want {
			seen[c] = true
		}
	}
}

func TestAgeGateDrift(t *testing.T) {
	var g ageGate
	// 300 ppm of drift for 3 days and a wrap of the sender's clock
	sent := uint32(0xffff0000)
	for s := uint32(0); s < 3*86400; s++ {
		now := s*1000 + s*3/10
		if !g.ok(now, sent+s*1000) {
			t.Fatal("refused at second", s)
		}
	}
	if g.ok(3*86400*1000+80000+11000, sent+(3*86400-1)*1000) {
		t.Fatal("stale one taken")
	}
}

func qpkt(port uint16, n int) *pkt {
	p := new(pkt)
	p.n = copy(p.buf[nonceLen+hdrLen:], tcpPkt("10.77.0.1", "10.77.0.2", port, 443, n))
	return p
}

func TestFairQueue(t *testing.T) {
	q := newFairQ(100_000)
	for k := 0; k < 200; k++ { // twice the limit
		p := qpkt(1000, 1000)
		p.buf[nonceLen+hdrLen+40] = byte(k)
		q.push(p)
	}
	if q.bytes > 100_000 || q.drops != 100 {
		t.Fatal(q.bytes, q.drops)
	}
	q.pop(nil, 4, 1<<20, nil)
	q.push(qpkt(2000, 60))
	out := q.pop(nil, 2, 1<<20, nil)
	if out[0].n != 60 && out[1].n != 60 {
		t.Fatal("the light one waits")
	}
	last := -1
	stop := make(chan struct{})
	close(stop)
	for {
		out := q.pop(nil, 64, 1<<20, stop)
		if out == nil {
			break
		}
		for _, p := range out {
			if s := int(p.inner()[40]); p.n == 1000 {
				if s <= last {
					t.Fatal("reordered", s, last)
				}
				last = s
			}
		}
	}
	if q.bytes != 0 || last != 199 {
		t.Fatal(q.bytes, last)
	}
	// two bulk ones share evenly
	for k := 0; k < 40; k++ {
		q.push(qpkt(1000, 1000))
		q.push(qpkt(3000, 1000))
	}
	n := 0
	for _, p := range q.pop(nil, 40, 1<<20, nil) {
		if binary.BigEndian.Uint16(p.inner()[20:]) == 1000 {
			n++
		}
	}
	if n < 18 || n > 22 {
		t.Fatal("share", n)
	}
}

func TestFairQueueConcurrent(t *testing.T) {
	q := newFairQ(1 << 30)
	const N = 20000
	go func() {
		for k := 0; k < N; k++ {
			q.push(qpkt(uint16(k%7), 60))
		}
	}()
	for got := 0; got < N; {
		got += len(q.pop(nil, 64, 1<<20, nil))
	}
}

func TestPacer(t *testing.T) {
	p := newPacer(80) // 10 bytes per µs
	now := time.Now()
	end := now
	for k := 0; k < 1000; k++ {
		if w := p.after(end, 1000); w > 0 {
			end = end.Add(w + 300*time.Microsecond) // oversleeps
		}
	}
	if d := end.Sub(now); d < 97*time.Millisecond || d > 102*time.Millisecond {
		t.Fatal(d)
	}
	if newPacer(0).after(now, 1e9) != 0 {
		t.Fatal("no limit")
	}
}

func TestConfig(t *testing.T) {
	good := `{"shared_key_file":"k","status_dir":"/tmp/x","paths":[{"name":"a","tun":"tou1","initiate":true,"local":"192.0.2.1:7000","remote":"192.0.2.2:7000","inner_local":"10.7.0.1","inner_peer":"10.7.0.2","ports":[443]}]}`
	dir := t.TempDir()
	hexKey := strings.Repeat("ab", 32)
	os.WriteFile(filepath.Join(dir, "k"), []byte(hexKey+"\n"), 0o600)
	f := filepath.Join(dir, "c.json")
	os.WriteFile(f, []byte(good), 0o600)
	c, key, err := LoadConfig(f)
	if err != nil || len(key) != 32 {
		t.Fatal(err)
	}
	if p := c.Paths[0]; p.innerMTU != 1500-28-overhead || p.RateMbit != 0 || p.QueueMs != defQueueMs {
		t.Fatalf("%+v", p)
	}
	for _, r := range [][2]string{
		{`"tun":"tou1"`, `"tun":"eth0"`}, {`"tun":"tou1"`, `"tun":"tou1/x"`}, {`"name":"a"`, `"name":"../a"`},
		{"10.7.0.2", "8.8.8.8"}, {"10.7.0.2", "10.7.0.1"}, {"192.0.2.2:7000", "[2001:db8::1]:7000"}, {"192.0.2.2:7000", "192.0.2.2:0"},
		{"[443]", "[]"}, {"[443]", "[0]"}, {`"ports"`, `"nope":1,"ports"`}, {`"ports"`, `"outer_mtu":9000,"ports"`}, {`"ports"`, `"rate_mbit":-1,"ports"`},
		{`"shared_key_file":"k"`, `"shared_key_file":"k","shared_key":"` + hexKey + `"`}, {`"shared_key_file":"k"`, `"shared_key":"` + hexKey[:20] + `"`},
		{`"shared_key_file":"k"`, `"shared_key":"zz` + hexKey + `"`},
	} {
		os.WriteFile(f, []byte(strings.Replace(good, r[0], r[1], 1)), 0o600)
		if _, _, err := LoadConfig(f); err == nil {
			t.Errorf("%v taken", r)
		} else if strings.Contains(err.Error(), hexKey[:20]) {
			t.Errorf("the key is in the error: %v", err)
		}
	}
	os.WriteFile(f, []byte(strings.Replace(good, `"shared_key_file":"k"`, `"hs2_config":"h.json"`, 1)), 0o600)
	os.WriteFile(filepath.Join(dir, "h.json"), []byte(`{"mode":"mtcp","shared_key":"`+hexKey+`"}`), 0o600)
	if _, k, err := LoadConfig(f); err != nil || !bytes.Equal(k, key) {
		t.Fatal(err)
	}
}

func TestStatusFile(t *testing.T) {
	i, _ := pair(t, false)
	dir := t.TempDir()
	if err := writeStatus(dir, i.status(time.Now())); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "p1.json"))
	var s Status
	if json.Unmarshal(b, &s) != nil || s.State != "down" || s.Counters["sessions"] != 1 {
		t.Fatalf("%s", b)
	}
}

func BenchmarkSealOpen(b *testing.B) {
	i, r := pair(b, false)
	in := tcpPkt("10.77.0.1", "10.77.0.2", 50000, 443, i.p.innerMTU)
	now := time.Now()
	b.SetBytes(int64(len(in)))
	for b.Loop() {
		if out, _ := r.handle(dataMsg(i, in, now), i.p.local, now); out == nil {
			b.Fatal()
		}
	}
}

// Bare acks hold whole buffers: their number is bounded too.
func TestFairQPacketBound(t *testing.T) {
	q := newFairQ(1 << 20)
	for i := 0; i < 5000; i++ {
		p := pktPool.Get().(*pkt)
		p.n = 40
		b := p.inner()
		b[0] = 0x45
		binary.BigEndian.PutUint32(b[20:], uint32(i%7))
		q.push(p)
	}
	if q.n != 1365 || q.drops != 5000-1365 || q.bytes != 40*1365 {
		t.Fatalf("holds %d packets, %d bytes, dropped %d", q.n, q.bytes, q.drops)
	}
	if out := q.pop(nil, 5000, 1<<30, nil); len(out) != 1365 || q.n != 0 || q.bytes != 0 {
		t.Fatalf("popped %d, left %d", len(out), q.n)
	}
}
