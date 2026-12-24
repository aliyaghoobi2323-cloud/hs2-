package engine

import (
	"net"
	"sync"
	"testing"
	"time"
)

type l618Conn struct {
	mu     sync.Mutex
	linger int
	closed time.Time
	clk    *l618Clock
}

func (c *l618Conn) SetLinger(n int) error { c.mu.Lock(); c.linger = n; c.mu.Unlock(); return nil }
func (c *l618Conn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed.IsZero() {
		c.closed = c.clk.now()
	}
	return nil
}

// l618Clock: ساعت آزمون؛ هر sleep آن را جلو می‌برد و tick را صدا می‌زند.
type l618Clock struct {
	t    time.Time
	tick func(time.Time)
}

func (c *l618Clock) now() time.Time { return c.t }
func (c *l618Clock) sleep(d time.Duration) {
	c.t = c.t.Add(d)
	if c.tick != nil {
		c.tick(c.t)
	}
}

type l618User struct {
	c        *l618Conn
	e        *l603End
	down, up *relayEnd
}

func l618Setup(t *testing.T, n int) (*l618Clock, []l618User) {
	z, dr, so, ex, w := zduOn.Load(), zduDraining.Load(), l618SoftOn.Load(), zduExitPeers.Load(), l618Window
	zduOn.Store(true)
	zduDraining.Store(true)
	l618SoftOn.Store(true)
	zduExitPeers.Store(nil)
	l618Window = 300 * time.Second
	l618D = l618Drain{}
	clk := &l618Clock{t: time.Now()}
	us := make([]l618User, n)
	for i := range us {
		u := l618User{c: &l618Conn{linger: -1, clk: clk}, down: &relayEnd{}, up: &relayEnd{}}
		u.e = l603TrackUp(u.c, u.down, u.up)
		us[i] = u
	}
	t.Cleanup(func() {
		zduOn.Store(z)
		zduDraining.Store(dr)
		l618SoftOn.Store(so)
		zduExitPeers.Store(ex)
		l618Window = w
		l618D = l618Drain{}
		for _, u := range us {
			u.e.done()
		}
	})
	return clk, us
}

// بیکارها پیش از هر فعال، یکنواخت پخش در پنجره، همه پیش از بستن پایانی؛ جریانی که
// پایانش رسیده RST نمی‌گیرد.
func TestL618IdleFirstSpread(t *testing.T) {
	clk, us := l618Setup(t, 320)
	idle, act := us[:300], us[300:]
	clk.tick = func(time.Time) {
		for i, u := range act {
			if i%2 == 0 { // نیمی تنها بارگذاری، نیمی تنها دانلود
				u.up.n.Add(100)
			} else {
				u.down.n.Add(100)
			}
		}
	}
	idle[7].down.state.Store(relayEndEOF)
	start := clk.t
	dl := start.Add(900 * time.Second)
	ZDUSoftDrain(dl, clk.now, clk.sleep)
	begin := dl.Add(-l618Final - 2*zduSoftLead - 300*time.Second)
	per := map[int64]int{}
	for i, u := range idle {
		if u.c.closed.IsZero() {
			t.Fatalf("idle %d still open at the final pace", i)
		}
		if u.c.closed.Before(begin.Add(-time.Second)) {
			t.Fatalf("idle %d closed %v before the window", i, begin.Sub(u.c.closed))
		}
		if want := 0; i != 7 && u.c.linger != want {
			t.Fatalf("idle %d closed with linger %d, want RST", i, u.c.linger)
		}
		per[int64(u.c.closed.Sub(begin)/(10*time.Second))]++
	}
	if idle[7].c.linger != -1 {
		t.Fatal("a complete stream was closed with an RST")
	}
	for k, n := range per {
		if n > 20 { // ۳۰۰ در ۳۰۰ ثانیه: ۱۰ در هر ۱۰ ثانیه
			t.Fatalf("%d closes in the 10 s at %d0 s: not spread", n, k)
		}
	}
	for i, u := range act {
		if !u.c.closed.IsZero() {
			t.Fatalf("active %d closed before the end", i)
		}
	}
	if n := l618FinalPace(clk.sleep); n < len(act) {
		t.Fatalf("final pace took %d, want %d", n, len(act))
	}
	for i, u := range act {
		if u.c.closed.IsZero() || u.c.linger != 0 {
			t.Fatalf("active %d: closed=%v linger=%d", i, !u.c.closed.IsZero(), u.c.linger)
		}
	}
}

// اتصال بیکاری که در پنجره فعال شود دیگر بسته نمی‌شود.
func TestL618WokenIsSpared(t *testing.T) {
	clk, us := l618Setup(t, 40)
	dl := clk.t.Add(900 * time.Second)
	begin := dl.Add(-l618Final - 2*zduSoftLead - 300*time.Second)
	woke := map[int]bool{}
	clk.tick = func(now time.Time) {
		if now.Before(begin.Add(30 * time.Second)) {
			return
		}
		for i, u := range us {
			if i%2 == 0 && (woke[i] || u.c.closed.IsZero()) {
				woke[i] = true
				u.down.n.Add(1)
			}
		}
	}
	ZDUSoftDrain(dl, clk.now, clk.sleep)
	if len(woke) < 10 {
		t.Fatalf("only %d woke: the closes were not spread", len(woke))
	}
	for i := range woke {
		if !us[i].c.closed.IsZero() {
			t.Fatalf("conn %d closed although it moved bytes", i)
		}
	}
}

// مهلت کوتاه: پنجره نیمی از تخلیه است؛ پیش از l618Quiet چیزی بیکار شمرده نمی‌شود.
func TestL618ShortDrain(t *testing.T) {
	clk, us := l618Setup(t, 50)
	start := clk.t
	ZDUSoftDrain(start.Add(110*time.Second), clk.now, clk.sleep)
	for i, u := range us {
		if u.c.closed.IsZero() || u.c.closed.Before(start.Add(l618Quiet)) {
			t.Fatalf("conn %d: closed at %v", i, u.c.closed.Sub(start))
		}
	}
}

func TestL618SoftKeyOffAndExit(t *testing.T) {
	clk, us := l618Setup(t, 10)
	if d := ZDUDrainEndPaceLead(2000); d <= l618Final+l618Flush || d+zduSoftLead >= l618Final+2*zduSoftLead {
		t.Fatalf("lead %v: the paced closes (%v) and their flush (%v) do not end before the deadline, or start inside the idle window", d, l618Final, l618Flush)
	}
	check := func(what string) {
		ZDUSoftDrain(clk.t.Add(900*time.Second), clk.now, clk.sleep)
		ZDUDrainEndPace(clk.sleep)
		for _, u := range us {
			if !u.c.closed.IsZero() {
				t.Fatal(what + ": closed a user")
			}
		}
		if d := ZDUDrainEndPaceLead(2000); d >= l618Final {
			t.Fatal(what + ": lead changed")
		}
	}
	l618SoftOn.Store(false)
	check("key off")
	l618SoftOn.Store(true)
	zduExitPeers.Store(&linkPeers{})
	rst := l618DrainRstOn.Load()
	l618DrainRstOn.Store(false)
	defer l618DrainRstOn.Store(rst)
	check("exit")
}

// خارج: پایان کاربر در تخلیه؛ جریان ناتمام RST، جریان تمام مانند پیش.
func TestL618KillExit(t *testing.T) {
	dr, k := zduDraining.Load(), l618DrainRstOn.Load()
	defer func() { zduDraining.Store(dr); l618DrainRstOn.Store(k) }()
	for _, c := range []struct{ drain, key, whole, abort bool }{
		{true, true, false, true}, {true, true, true, false}, {true, false, false, false}, {false, true, false, false},
	} {
		zduDraining.Store(c.drain)
		l618DrainRstOn.Store(c.key)
		a, b := net.Pipe()
		defer b.Close()
		mc := newMConnExit(61890)
		mc.attach(a, mconnRoleJoin)
		if c.whole {
			mc.CloseWrite()
		}
		mc.l618Kill()
		mc.mu.Lock()
		got := mc.ended && mc.err == errMConnAborted
		mc.mu.Unlock()
		if got != c.abort {
			t.Fatalf("%+v: aborted=%v", c, got)
		}
		mc.abort()
	}
}

// هزینهٔ یک گام پیمایش (هر ۵ ث در پروسهٔ کهنه) با ۶۰۰۰۰ کاربر.
func BenchmarkL618Scan60k(b *testing.B) {
	d := &l618Drain{}
	c := &l618Conn{clk: &l618Clock{}}
	es := make([]*l603End, 60000)
	ups := make([]*relayEnd, len(es))
	for i := range es {
		ups[i] = &relayEnd{}
		es[i] = l603TrackUp(c, &relayEnd{}, ups[i])
	}
	now := time.Now()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := i % 7; j < len(ups); j += 7 {
			ups[j].n.Add(1)
		}
		d.scan(now.Add(time.Duration(i) * time.Second))
	}
	b.StopTimer()
	for _, e := range es {
		e.done()
	}
}
