package engine

import (
	"io"
	"sync/atomic"
	"testing"
	"time"
)

func l637Set(t *testing.T, on bool) *atomic.Bool {
	o, os := l637Wake.Load(), b449DarkSilent
	t.Cleanup(func() { l637Wake.Store(o); b449DarkSilent = os })
	setLite(t, true)
	resetLiteBudget()
	l637Wake.Store(on)
	dark := new(atomic.Bool)
	b449DarkSilent = func(*msub) bool { return dark.Load() }
	return dark
}

// l637Conn: اتصال ایران که هر زیراتصالش در لینک مرده گم می‌شود؛ شمار باز کردن‌ها.
func l637Conn(t *testing.T, id uint64) (*mConn, *atomic.Int64) {
	n := new(atomic.Int64)
	m, err := newMConnIran(id, func(mPlane, []any) (mSub, any, error) {
		r, w := io.Pipe()
		return l606Hole{r, w}, int(n.Add(1)), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, m)
	t.Cleanup(m.abort)
	return m, n
}

// درخواست نیمه‌بسته روی لینک مرده: بی کلید مدیر خواب می‌ماند؛ با کلید زیراتصال تازه باز می‌شود و از سقف
// چهار زیراتصال نمی‌گذرد. مقصد کند روی لینک زنده: هیچ باز کردنی.
func TestL637HalfClosedWakes(t *testing.T) {
	for i, c := range []struct {
		name     string
		on, dark bool
	}{{"خاموش", false, true}, {"روشن", true, true}, {"مقصد کند", true, false}} {
		t.Run(c.name, func(t *testing.T) {
			dark := l637Set(t, c.on)
			m, n := l637Conn(t, uint64(6370+i))
			m.Write([]byte("request"))
			m.CloseWrite()
			time.Sleep(mLitePoll + 200*time.Millisecond) // نوبت یک‌ثانیه‌ای پیش از نیمه‌بستن، اگر بود، گذشت
			dark.Store(c.dark)
			time.Sleep(2500 * time.Millisecond)
			if v := n.Load(); (v > 1) != (c.on && c.dark) || v > 4 {
				t.Fatalf("%d زیراتصال باز شد", v)
			}
			m.mu.Lock()
			looks := m.l637N
			m.mu.Unlock()
			if !c.on && looks != 0 || looks > l637FastN+4 {
				t.Fatalf("%d نگاه", looks)
			}
		})
	}
}

// کران‌ها: پیش از نیمه‌بستن، پس از نخستین بایت پاسخ، پس از FIN خارج، بالای سه زیراتصال و پس از
// l637For نوبتی نیست؛ نوبت دیگران دست نمی‌خورد.
func TestL637Bounds(t *testing.T) {
	l637Set(t, true)
	now := time.Now()
	look := func(m *mConn, k int, at time.Time, d time.Duration) time.Duration {
		m.mu.Lock()
		defer m.mu.Unlock()
		live := make([]*msub, k)
		for i := range live {
			live[i] = m.subs[0]
		}
		return m.l637WakeLocked(live, at, d, false)
	}
	m, _ := l637Conn(t, 6380)
	if d := look(m, 1, now, 0); d != 0 {
		t.Fatal("پیش از نیمه‌بستن", d)
	}
	m.Write([]byte("request"))
	m.CloseWrite()
	if d := look(m, 4, now, 0); d != 0 {
		t.Fatal("چهار زیراتصال", d)
	}
	if d := look(m, 1, now, 50*time.Millisecond); d != 50*time.Millisecond {
		t.Fatal("نوبت دیگری", d)
	}
	m.mu.Lock()
	m.l637At, m.l637Nx, m.l637N = time.Time{}, time.Time{}, 0
	m.mu.Unlock()
	n, at := 0, now
	for d := look(m, 3, at, 0); d > 0; d = look(m, 3, at, 0) {
		n++
		at = at.Add(d)
	}
	if n < l637FastN || n > l637FastN+int(l637For/mLitePoll) || at.Sub(now) > l637For+mLitePoll {
		t.Fatalf("%d نگاه در %v", n, at.Sub(now))
	}
	if d := look(m, 1, at.Add(time.Hour), 0); d != 0 {
		t.Fatal("پس از مهلت", d)
	}
	for i, f := range []func(*mConn){
		func(m *mConn) { m.r.mu.Lock(); m.r.next = 1; m.r.mu.Unlock() },
		func(m *mConn) { m.recvFin(500) },
	} {
		m, _ := l637Conn(t, uint64(6381+i))
		m.Write([]byte("request"))
		m.CloseWrite()
		f(m)
		if d := look(m, 1, now, 0); d != 0 {
			t.Fatal("پاسخ رسیده", i, d)
		}
	}
}

// درخواست تنها روی زیراتصال نخست رفت و لینک آن پس از پیوستن hedge خاموش شد: با کلید بایت‌ها یک بار به
// زیراتصال زنده می‌رود؛ بی کلید، یا تا لینک خاموش نیست، نه.
func TestL637RequestToLiveSub(t *testing.T) {
	for _, on := range []bool{false, true} {
		m, a, b, dark := l596WatchConn(t, true)
		l637Set(t, on)
		m.l480Old = nil
		m.primary.Store(a)
		m.iran, m.wclosed = true, true
		c := cs223Chunk(m.sendOff, 100)
		m.sendOff += 100
		a.sent = append(a.sent, sentRec{c: c, t: time.Now()})
		b.dcMtr.lastRd.Store(ctrlNow())
		now := time.Now()
		look := func() {
			m.mu.Lock()
			m.l637WakeLocked(m.subs, now, 0, false)
			m.mu.Unlock()
			now = now.Add(l637Fast)
			for range 3 {
				l596Tick(time.Now(), ctrlNow())
			}
		}
		if look(); m.l596Reg || len(b.q) != 0 {
			t.Fatal("لینک سالم در فهرست رفت")
		}
		dark[a] = true
		look()
		look()
		if lo, hi, n := l477Offs(b); on && (n != 100 || hi-lo != 100) || !on && n != 0 {
			t.Fatalf("کلید %v: %d بایت [%d,%d) روی زیراتصال زنده", on, n, lo, hi)
		}
	}
}
