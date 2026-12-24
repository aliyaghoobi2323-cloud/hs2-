package engine

import (
	"bytes"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xtaci/smux"
)

// l620Pair: جفت raw با نیمه‌بستن؛ لینک raw از نگاه ایران تاریک است (dark) و هسته ACK نشنیده.
func l620Pair(t *testing.T, keep, soft bool) (*tNet, *mConn, *mConn, *mconnTable) {
	t.Helper()
	l597Keys(t, false, true)
	ok, os, oh, ow := l620Keep.Swap(keep), l620Soft.Swap(soft), l608HcRescue.Swap(true), l613HcWatch.Swap(true)
	otomb := l502TombOn.Swap(true)
	n, iran, exit := newRescuePair(t)
	t.Cleanup(func() {
		l620Keep.Store(ok)
		l620Soft.Store(os)
		l608HcRescue.Store(oh)
		l613HcWatch.Store(ow)
		l502TombOn.Store(otomb)
		l608AckHook.Store(nil)
	})
	for _, m := range []*mConn{iran, exit} {
		m.raw1.rw = l608Raw{m.raw1.rw.(*tSub)}
		m.SetHalfOpen(true)
	}
	sil := func(s *msub) bool { return s == iran.raw1 }
	alt := func(*msub) bool { return true }
	no := func(*msub) bool { return false }
	ack := func(*msub) time.Duration { return time.Minute }
	l596SilentHook.Store(&sil)
	l597AltHook.Store(&alt)
	l573SilHook.Store(&no)
	l608AckHook.Store(&ack)
	tbl := newMConnTable()
	tbl.create(exit.id, exit)
	return n, iran, exit, tbl
}

// l620Request: درخواست به خارج رسید و هر دو سو FIN آن را دارند.
func l620Request(t *testing.T, iran, exit *mConn, req []byte) {
	t.Helper()
	both(t, func() error { return xfer(iran, req, 1000, 0) }, func() error { return readN(exit, req) })
	if !exit.rawHalfFin() {
		t.Fatal("خارج نیمه‌بسته نشد")
	}
}

func l620ReadAll(m *mConn) chan []byte {
	ch := make(chan []byte, 1)
	go func() {
		b, err := io.ReadAll(m)
		if err != nil {
			b = append([]byte("خطا: "+err.Error()+" "), b...)
		}
		ch <- b
	}()
	return ch
}

// پاسخ روی لینک مرده ماند و اتصال در خارج تمیز تمام شد: RESCUE همان بایت‌ها را می‌گیرد.
func TestL620KeptAnswer(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{false: "off", true: "on"}[on], func(t *testing.T) {
			n, iran, exit, tbl := l620Pair(t, on, true)
			req, resp := randBytes(4000, 981), randBytes(5000, 982)
			l620Request(t, iran, exit, req)
			n.link(0).iran.drop.Store(true)
			n.link(0).exit.drop.Store(true)
			if err := xfer(exit, resp, 1000, 0); err != nil {
				t.Fatal(err)
			}
			if err := exit.CloseWrite(); err != nil {
				t.Fatal(err)
			}
			raw := exit.raw1.rw
			exit.raw1.rw = l620NoClose{raw.(l608Raw)} // لینک تاریک: بستن هم به ایران نمی‌رسد
			t.Cleanup(func() { raw.Close() })
			exit.Close()
			tbl.remove(exit.id, exit)
			g := tbl.l620Ghost(exit.id)
			if (g != nil) != on {
				t.Fatalf("جانشین: %v", g != nil)
			}
			if !on {
				return
			}
			if g2 := tbl.l620Ghost(exit.id); g2 != nil || tbl.peek(exit.id) != g {
				t.Fatal("جانشین دوم ساخته شد")
			}
			n.exit = g
			got := l620ReadAll(iran)
			if err := iran.CloseWrite(); err != nil {
				t.Fatal(err)
			}
			select {
			case b := <-got:
				if !bytes.Equal(b, resp) {
					t.Fatalf("پاسخ: %d بایت از %d", len(b), len(resp))
				}
			case <-time.After(5 * time.Second):
				t.Fatal("پاسخ نرسید")
			}
			iran.Close()
			mWaitFor(t, "رفتن جانشین از جدول", 8*time.Second, func() bool { return tbl.peek(exit.id) == nil })
			if l := tbl.l620Ghost(exit.id); l == nil { // تکرار پس از پایان جانشین
				t.Fatal("پاسخ پس از یک بار دادن رفت")
			} else {
				l.Close()
				mWaitFor(t, "پایان جانشین دوم", 8*time.Second, func() bool { return tbl.peek(exit.id) == nil })
			}
		})
	}
}

type l620NoClose struct{ l608Raw }

func (l620NoClose) Close() error { return nil }

// خارج RESCUE را نمی‌پذیرد و پاسخ روی raw در راه است: نجات نرم آن را نمی‌شکند. rst: رد با RST،
// یک پرسش بس است. eof: پیوستن بی پاسخ بسته شد (اتصال همان دم تمام‌شده)؛ پرسش‌ها با مکث و کران‌دار.
func TestL620RefusedKeepsRaw(t *testing.T) {
	for _, c := range []struct {
		name      string
		soft, rst bool
	}{{name: "off", rst: true}, {name: "rst", soft: true, rst: true}, {name: "eof", soft: true}} {
		t.Run(c.name, func(t *testing.T) {
			n, iran, exit, _ := l620Pair(t, false, c.soft)
			req, resp := randBytes(4000, 981), randBytes(5000, 982)
			l620Request(t, iran, exit, req)
			var mu sync.Mutex
			var asked []time.Time
			n.join = func(s *tSub) { // مانند serveMConnSub بی اتصال
				if _, err := io.ReadFull(s, make([]byte, mRescueLen)); err == nil {
					mu.Lock()
					asked = append(asked, time.Now())
					mu.Unlock()
					if c.rst {
						s.Write([]byte{mRecRst})
					}
				}
				s.Close()
			}
			got := l620ReadAll(iran)
			r0, l0 := l620SStat.refused.Load(), l620SStat.lost.Load()
			if err := iran.CloseWrite(); err != nil {
				t.Fatal(err)
			}
			switch {
			case !c.soft:
				mWaitFor(t, "شکستن", 4*time.Second, func() bool {
					mu.Lock()
					defer mu.Unlock()
					return iran.rscCut.Load() && len(asked) > 0
				})
			case c.rst:
				mWaitFor(t, "رد RESCUE", 4*time.Second, func() bool { return l620SStat.refused.Load() > r0 })
			default:
				mWaitFor(t, "پایان پرسش‌ها", 6*time.Second, func() bool { return l620SStat.lost.Load() > l0 })
			}
			mu.Lock()
			k := len(asked)
			for i := 1; i < k; i++ {
				if d := asked[i].Sub(asked[i-1]); d < l597Again*9/10 {
					t.Errorf("پرسش %d پس از %v", i, d)
				}
			}
			mu.Unlock()
			if want := map[bool]int{true: 1, false: len(l620Waits)}[c.rst]; k != want {
				t.Fatalf("%d پرسش، نه %d", k, want)
			}
			go func() { xfer(exit, resp, 1000, 0); exit.raw1.rw.(l608Raw).tSub.Close() }()
			select {
			case b := <-got:
				if bytes.Equal(b, resp) != c.soft {
					t.Fatalf("نرم %v: %d بایت از %d", c.soft, len(b), len(resp))
				}
			case <-time.After(4 * time.Second):
				t.Fatal("پایان نیامد")
			}
		})
	}
}

// خوانندهٔ raw پایانی را که خارج با پذیرفتن RESCUE ساخت خوانده و هنوز به l620Hold نرسیده که ACK
// می‌رسد و ایران می‌بُرد: پاسخ بریده نباید پایان تمیز بگیرد.
func TestL620EndThenSwitch(t *testing.T) {
	n, iran, exit, _ := l620Pair(t, false, true)
	req, resp := randBytes(4000, 981), randBytes(9000, 982)
	l620Request(t, iran, exit, req)
	both(t, func() error { return xfer(exit, resp[:3000], 1000, 0) }, func() error { return readN(iran, resp[:3000]) })
	n.link(0).exit.drop.Store(true)
	if err := xfer(exit, resp[3000:], 1000, 0); err != nil {
		t.Fatal(err)
	}
	n.hook = func(l *tLink) { l.exit.turn.Store(int64(100 * time.Millisecond)) } // ACK پس از پایان raw
	var hit atomic.Bool
	h := func(m *mConn, err error) {
		if m != iran || err != io.EOF || !hit.CompareAndSwap(false, true) {
			return
		}
		for end := time.Now().Add(3 * time.Second); !m.rscCut.Load() && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond) // cutRaw تا انتظار rmu
	}
	l620EndHook.Store(&h)
	defer l620EndHook.Store(nil)
	got := l620ReadAll(iran)
	if err := iran.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	mWaitFor(t, "پذیرش RESCUE", 4*time.Second, func() bool { return exit.rscCut.Load() })
	exit.CloseWrite()
	select {
	case b := <-got:
		if !bytes.Equal(b, resp[3000:]) {
			t.Fatalf("پاسخ: %d بایت از %d", len(b), len(resp)-3000)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("پاسخ نرسید")
	}
	if !hit.Load() {
		t.Fatal("پایان raw خوانده نشد: آزمون چیزی نسنجید")
	}
}

// همان درهم‌رفتگی با کلیدهای خاموش (تولید): RESCUE تنها پس از بیرون رفتن خواننده از raw می‌رود،
// پس خارج تا خواننده درگیر است چیزی را نمی‌بُرد.
func TestL620HardAsksAfterReader(t *testing.T) {
	_, iran, exit, _ := l620Pair(t, false, false)
	req, resp := randBytes(4000, 981), randBytes(5000, 982)
	l620Request(t, iran, exit, req)
	if err := iran.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	iran.rmu.Lock() // خواننده میان خواندن و داوری
	mWaitFor(t, "بریدن سخت", 4*time.Second, func() bool { return iran.rscCut.Load() })
	time.Sleep(100 * time.Millisecond)
	cut := exit.rscCut.Load()
	iran.rmu.Unlock()
	if cut {
		t.Fatal("خارج پیش از بیرون رفتن خواننده RESCUE گرفت")
	}
	got := l620ReadAll(iran)
	mWaitFor(t, "پذیرش RESCUE", 4*time.Second, func() bool { return exit.rscCut.Load() })
	if err := xfer(exit, resp, 1000, 0); err != nil {
		t.Fatal(err)
	}
	exit.CloseWrite()
	if b := <-got; !bytes.Equal(b, resp) {
		t.Fatalf("پاسخ: %d بایت از %d", len(b), len(resp))
	}
}

// smux واقعی: جریان raw که خارج بی CloseWrite می‌بندد پیش از EOF نشانهٔ «رها شده» دارد.
func TestL620SmuxCutMarked(t *testing.T) {
	a, b := net.Pipe()
	cs, err := smux.Client(a, newSmuxConfig())
	if err != nil {
		t.Fatal(err)
	}
	ss, err := smux.Server(b, newSmuxConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	defer ss.Close()
	for i := range 200 {
		st, err := cs.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		st.SetHalfOpen(true)
		st.Write([]byte("x"))
		st.CloseWrite()
		es, err := ss.AcceptStream()
		if err != nil {
			t.Fatal(err)
		}
		es.SetHalfOpen(true)
		es.Write(make([]byte, 100))
		if i%2 == 1 {
			es.CloseWrite() // پاسخ کامل: بی نشانه
		}
		es.Close()
		if k, err := io.ReadAll(struct{ io.Reader }{st}); len(k) != 100 || err != nil {
			t.Fatalf("%d %v", len(k), err)
		}
		m := &mConn{raw1: &msub{rw: st}}
		if m.l597Aband() != (i%2 == 0) {
			t.Fatalf("دور %d: نشانه %v", i, i%2 != 0)
		}
		st.Close()
	}
}

// خارج RESCUE را پذیرفت و raw را بست، ولی ACK آن دیرتر از آن بستن می‌رسد: پایان raw پایان پاسخ نیست.
func TestL620CloseBeforeAck(t *testing.T) {
	n, iran, exit, _ := l620Pair(t, false, true)
	req, resp := randBytes(4000, 981), randBytes(9000, 982)
	l620Request(t, iran, exit, req)
	both(t, func() error { return xfer(exit, resp[:3000], 1000, 0) }, func() error { return readN(iran, resp[:3000]) })
	n.link(0).exit.drop.Store(true)
	n.hook = func(l *tLink) { l.exit.turn.Store(int64(200 * time.Millisecond)) }
	if err := xfer(exit, resp[3000:], 1000, 0); err != nil {
		t.Fatal(err)
	}
	h0 := l620SStat.held.Load()
	got := l620ReadAll(iran)
	if err := iran.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	go func() {
		mWaitFor(t, "پذیرش RESCUE", 4*time.Second, func() bool { return exit.rscCut.Load() })
		exit.CloseWrite()
	}()
	select {
	case b := <-got:
		if !bytes.Equal(b, resp[3000:]) {
			t.Fatalf("پاسخ: %d بایت از %d", len(b), len(resp)-3000)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("پاسخ نرسید")
	}
	if l620SStat.held.Load() == h0 {
		t.Fatal("پایان raw پیش از ACK نیامد: آزمون چیزی نسنجید")
	}
}

// پیوستن نخست بی پاسخ می‌میرد: RESCUE دوباره با همان عددها.
func TestL620AskAgain(t *testing.T) {
	n, iran, exit, _ := l620Pair(t, false, true)
	req, resp := randBytes(4000, 981), randBytes(5000, 982)
	l620Request(t, iran, exit, req)
	n.link(0).exit.drop.Store(true)
	if err := xfer(exit, resp, 1000, 0); err != nil {
		t.Fatal(err)
	}
	n.hook = func(l *tLink) {
		if l.key == 1 {
			l.exit.drop.Store(true) // خارج می‌پذیرد، پاسخش گم می‌شود
		}
	}
	got := l620ReadAll(iran)
	if err := iran.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	go func() {
		mWaitFor(t, "پذیرش RESCUE", 4*time.Second, func() bool { return exit.rscCut.Load() })
		exit.CloseWrite()
	}()
	select {
	case b := <-got:
		if !bytes.Equal(b, resp) {
			t.Fatalf("پاسخ: %d بایت از %d", len(b), len(resp))
		}
	case <-time.After(6 * time.Second):
		t.Fatal("پاسخ نرسید")
	}
}

// پیوستن نخست بی پاسخ ماند و دیگر لینکی نیست: نجات نرم کران دارد و raw کار خود را می‌کند.
func TestL620NoLinkForRetry(t *testing.T) {
	n, iran, exit, _ := l620Pair(t, false, true)
	req, resp := randBytes(4000, 981), randBytes(5000, 982)
	l620Request(t, iran, exit, req)
	n.exit = newMConnExit(77)
	defer n.exit.Close()
	n.hook = func(l *tLink) {
		l.exit.drop.Store(true) // پاسخی نمی‌آید
		n.fail.Store(true)
	}
	got := l620ReadAll(iran)
	l0 := l620SStat.lost.Load()
	if err := iran.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	mWaitFor(t, "پایان تلاش", 6*time.Second, func() bool { return l620SStat.lost.Load() > l0 })
	if n.count(planeLight) != 2 {
		t.Fatalf("%d زیراتصال", n.count(planeLight))
	}
	go func() { xfer(exit, resp, 1000, 0); exit.raw1.rw.(l608Raw).tSub.Close() }()
	select {
	case b := <-got:
		if !bytes.Equal(b, resp) {
			t.Fatalf("پاسخ: %d بایت از %d", len(b), len(resp))
		}
	case <-time.After(4 * time.Second):
		t.Fatal("پاسخ نرسید")
	}
}

// انبار: سقف بایت، سند ACK پس از l620Min، پایان زمان، و تهی شدن شمارش حافظه.
func TestL620StoreBounds(t *testing.T) {
	oc := l620CapV.Load()
	defer l620CapV.Store(oc)
	tbl := newMConnTable()
	st := &tbl.l620
	var proven atomic.Bool
	st.min, st.life = 60*time.Millisecond, 400*time.Millisecond
	st.ack = func(*net.TCPConn) (linkAck, bool) {
		if proven.Load() {
			return linkAck{acked: 100}, true
		}
		return linkAck{unacked: 3, acked: 100}, true
	}
	mem := func() int64 { st.mu.Lock(); defer st.mu.Unlock(); return st.mem }
	has := func(id uint64) bool { _, _, ok := st.get(id); return ok }
	put := func(id uint64, n int, tc *net.TCPConn) {
		tbl.l620Put(&mConn{rescueState: rescueState{l620State: l620State{l620Kept: &l620Ans{id: id, at: time.Now(), data: make([]byte, n), tc: tc, acked: 1 << 30}}}})
	}
	l620CapV.Store(10 * (1000 + l620Over))
	for id := uint64(1); id <= 50; id++ {
		put(id, 1000, nil)
		if m := mem(); m > l620CapV.Load() {
			t.Fatalf("سقف شکست: %d", m)
		}
	}
	if has(40) || !has(41) {
		t.Fatal("کهنه‌ترین‌ها باید بروند و تازه‌ها بمانند")
	}
	mWaitFor(t, "پایان زمان", 3*time.Second, func() bool { return mem() == 0 })
	p0 := l620Stat.proven.Load()
	put(60, 1000, &net.TCPConn{}) // بی سند
	time.Sleep(150 * time.Millisecond)
	if !has(60) || l620Stat.proven.Load() != p0 {
		t.Fatal("پاسخ بی سند رفت")
	}
	mWaitFor(t, "پایان زمان بی سند", 3*time.Second, func() bool { return mem() == 0 })
	proven.Store(true)
	put(61, 1000, &net.TCPConn{})
	if !has(61) {
		t.Fatal("پاسخ پیش از کمینهٔ زمان رفت")
	}
	mWaitFor(t, "سند ACK", 300*time.Millisecond, func() bool { return !has(61) })
	if mem() != 0 || l620Stat.proven.Load() != p0+1 {
		t.Fatal("شمارش")
	}
}
