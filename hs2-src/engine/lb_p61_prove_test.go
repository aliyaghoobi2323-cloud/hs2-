package engine

import (
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xtaci/smux"
)

// p61Black مانند فیلتر: پس از passN نوشتن، بایت‌ها گم می‌شوند.
type p61Black struct {
	net.Conn
	left atomic.Int64
}

func (c *p61Black) Write(p []byte) (int, error) {
	if c.left.Add(-1) < 0 {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func p61Pair(t *testing.T, passN int64, serve func(*smux.Stream)) *smux.Stream {
	a, b := net.Pipe()
	x := &p61Black{Conn: a}
	x.left.Store(passN)
	cl, err := smux.Client(x, nil)
	if err != nil {
		t.Fatal(err)
	}
	sv, _ := smux.Server(b, nil)
	t.Cleanup(func() { cl.Close(); sv.Close(); a.Close(); b.Close() })
	go func() {
		if s, err := sv.AcceptStream(); err == nil {
			serve(s)
		}
	}()
	s, err := cl.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestP61Echo(t *testing.T) {
	proven := make(chan bool, 1)
	serve := func(s *smux.Stream) {
		var k [1]byte
		s.Read(k[:])
		if k[0] != kindProve {
			t.Errorf("kind %d", k[0])
		}
		p61Serve(s, func() {}, func() byte { proven <- true; return p61Clean })
	}
	if err := p61Echo(p61Pair(t, 1<<40, serve)); err != nil {
		t.Fatalf("clean path: %v", err)
	}
	select {
	case <-proven:
	case <-time.After(2 * time.Second):
		t.Fatal("the exit saw no proof")
	}
	t0 := time.Now()
	if err := p61Echo(p61Pair(t, 2, serve)); err == nil || errors.Is(err, errP61Old) {
		t.Fatalf("black path: %v", err)
	}
	if d := time.Since(t0); d > p61Total+time.Second {
		t.Fatalf("black path took %v", d)
	}
	select {
	case <-proven:
		t.Fatal("proof on a black path")
	default:
	}
	if err := p61Echo(p61Pair(t, 1<<40, func(s *smux.Stream) { var k [1]byte; s.Read(k[:]); s.Close() })); !errors.Is(err, errP61Old) {
		t.Fatalf("older exit: %v", err)
	}
}

// خارج: بریدهٔ خاموش با نمونهٔ «سالم» یا بی‌نمونگی برنمی‌گردد؛ با سند همان دم برمی‌گردد.
func TestP61ExitHoldsAndProves(t *testing.T) {
	withSilent(t, true)
	lb, _ := NewLB(twoPaths(50, 50), nil)
	lb.SetAuto(true)
	old := lbAuto2
	lbAuto2 = true
	t.Cleanup(func() { lbAuto2 = old })
	clock := time.Unix(1e9, 0)
	lb.now = func() time.Time { return clock }
	mtr := &linkMeter{}
	for k := 0; k < 6; k++ {
		l := new(int)
		lb.dialVia(func(LBPath) (any, error) { return l, nil })
		h := lbHooks{}
		if lb.held[l] == 1 {
			h.mtr = mtr
		}
		lb.attach(l, h)
	}
	k1 := lb.paths[1].Name()
	good := q2Reading{loss: 0, segs: 1000}
	tick := func(r q2Reading) {
		clock = clock.Add(lb2QualEvery)
		lb.adapt2(map[int]q2Reading{0: good, 1: r})
	}
	lb.p61.seen()
	for k := 0; k < 3; k++ {
		tick(q2Reading{loss: 1, silent: true})
	}
	if !lb.judge.p[k1].cut || !lb.p61.held(k1) {
		t.Fatal("silent path not cut or not unproven")
	}
	for k := 0; k < 40; k++ {
		lb.p61.seen()
		tick(good)
	}
	if !lb.judge.p[k1].cut || lb.mult[1] > lb2Floor+1e-9 {
		t.Fatalf("came back without a proof: cut %v mult %v", lb.judge.p[k1].cut, lb.mult[1])
	}
	if r := lb.report(); !r.Paths[1].Cut || !p61SilentWhy(r.Paths[1].Reason) {
		t.Fatalf("report %+v", r.Paths[1])
	}
	lb.p61Proven(mtr, tcpStat{})
	if lb.judge.p[k1].cut || lb.p61.held(k1) || lb.mult[1] < 0.5 {
		t.Fatal("proof did not bring it back")
	}
	// گذشت ولی با افت ۲۰٪: سهم نمی‌گیرد، بریدهٔ عادی است
	for k := 0; k < 3; k++ {
		tick(q2Reading{loss: 1, silent: true})
	}
	for l, h := range lb.hooks {
		if h.mtr == mtr {
			h.stats = func() (tcpStat, bool) { return tcpStat{retrans: 20, segsOut: 100}, true }
			lb.hooks[l] = h
		}
	}
	old0 := tcpStat{retrans: 10, segsOut: 50} // پیش از آزمون
	if v := lb.p61Proven(mtr, old0); v != p61Again || !lb.p61.held(k1) {
		t.Fatalf("first lossy pass: %d", v)
	}
	if v := lb.p61Proven(mtr, old0); v != p61Lossy || !lb.judge.p[k1].cut || lb.mult[1] > lb2Floor+1e-9 || p61SilentWhy(lb.judge.p[k1].cutWhy) {
		t.Fatalf("lossy proof: %d cut %v mult %v", v, lb.judge.p[k1].cut, lb.mult[1])
	}
	for k := 0; k < 40 && lb.judge.p[k1].cut; k++ {
		tick(good)
	}
	if lb.judge.p[k1].cut {
		t.Fatal("the loss rule never lifted it")
	}
	// ایران نسخهٔ کهنه شد: نشان پس از p61Forget می‌افتد
	for k := 0; k < 3; k++ {
		tick(q2Reading{loss: 1, silent: true})
	}
	for k := 0; k < 30; k++ {
		tick(good)
	}
	if lb.p61.on() || lb.judge.p[k1].cut {
		t.Fatal("stuck unproven with an old edge")
	}
}

func TestP61Cooldown(t *testing.T) {
	lb, _ := NewLB(twoPaths(50, 50), nil)
	to := &net.OpError{Op: "read", Net: "tcp", Err: p61TO{}}
	if lb.p61Cooldown(lbProbeEvery, to) != lbProbeEvery {
		t.Fatal("short cooldown with an old edge")
	}
	lb.p61.seen()
	if lb.p61Cooldown(lbProbeEvery, to) != p61Cool || lb.p61Cooldown(lbProbeEvery, errors.New("EOF")) != lbProbeEvery {
		t.Fatal("cooldown")
	}
}

type p61TO struct{}

func (p61TO) Error() string   { return "i/o timeout" }
func (p61TO) Timeout() bool   { return true }
func (p61TO) Temporary() bool { return true }

// آستانهٔ برگشت با بهترین مسیر مرده بی‌معنا نمی‌شود.
func TestP61OKBar(t *testing.T) {
	j := newQ2Judge(lb2Floor, "a", "b", nil)
	*j.path("x>y") = q2Path{have: true, ewma: 1}
	if b := j.okBar(); b > p61OKBarMax {
		t.Fatalf("bar %v", b)
	}
}

// ایران: مسیر نامعلوم هیچ اتصال تازه‌ای نمی‌گیرد؛ با سند همان دم؛ سند لینک کهنه‌تر از یک شکست پذیرفته نیست؛ همه نامعلوم = مانند پیش.
func TestP61EdgeKeepsUsersOff(t *testing.T) {
	withAuto2(t)
	m, ls := pathLinks("a>x", "a>x", "b>x", "b>x")
	m.steer = newSteerState()
	count := func() (a, b int) {
		for i := 0; i < 400; i++ {
			l, rel, ok := m.Pick()
			if !ok {
				t.Fatal("no pick")
			}
			if linkIndex(ls, l) < 2 {
				a++
			} else {
				b++
			}
			rel()
			m.mu.Lock()
			for _, ml := range m.links {
				ml.picks, ml.pickHist = 0, [pickWindow - 1]int{}
				ml.fpPicks.Store(0)
			}
			m.mu.Unlock()
		}
		return
	}
	now := time.Unix(1000, 0) // edgeReport
	edgeReport(m, map[string]repPath{"a>x": {95, 1, 0.003, false}, "b>x": {5, 0.1, 1, true}})
	for i := range m.steer.rep.Paths {
		if m.steer.rep.Paths[i].Cut {
			m.steer.rep.Paths[i].Reason = "unproven"
		}
	}
	m.mu.Lock()
	m.steerTickLocked(now, 2*time.Second)
	p := m.steer.p61.p["b>x"]
	m.mu.Unlock()
	if !p.sus {
		t.Fatal("not suspect")
	}
	if _, b := count(); b != 0 {
		t.Fatalf("unproven path got %d new connections", b)
	}
	p.flight = 3
	m.p61Done("b>x", p, 9, errors.New("i/o timeout"))
	m.p61Done("b>x", p, 4, nil)
	if !p.sus {
		t.Fatal("an older link's pass counted")
	}
	m.p61Done("b>x", p, 9, nil)
	if _, b := count(); p.sus || b == 0 {
		t.Fatalf("proof ignored: suspect %v, %d picks", p.sus, b)
	}
	m.mu.Lock()
	for k, x := range m.steer.p61.p {
		m.p61SuspectLocked(k, x, now, "silent: test")
	}
	m.steerTickLocked(now.Add(2*time.Second), 2*time.Second)
	m.mu.Unlock()
	count() // همه نامعلوم: انتخاب باز هم هست
}
