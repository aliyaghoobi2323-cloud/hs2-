package engine

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func l627Keys(t *testing.T, on bool) {
	l606Keys(t, true)
	a, b := l627Rec.Load(), l627Fin.Load()
	t.Cleanup(func() { l627Rec.Store(a); l627Fin.Store(b) })
	l627Rec.Store(on)
	l627Fin.Store(on)
}

// دستهٔ T (۸۵ از ۱۳۵ شکست قطع): پاسخ روی لینک مرده ماند و اتصال خارج تمیز تمام شد؛ زیراتصال
// دیررس ایران (hedge، first یا join) همان پاسخ را با پایان می‌گیرد و مقصد درخواست دوم نمی‌بیند.
func TestL627LateSubGetsAnswer(t *testing.T) {
	oj := mconnJoinWait
	t.Cleanup(func() { mconnJoinWait = oj })
	mconnJoinWait = 50 * time.Millisecond
	for _, on := range []bool{false, true} {
		for i, role := range []byte{mconnRoleHedge, mconnRoleFirst, mconnRoleJoin} {
			t.Run(fmt.Sprint(on, "/role", role), func(t *testing.T) {
				l627Keys(t, on)
				live := l627Stat.live.Load()
				cs, tbl, got := l577Exit(t)
				id := uint64(6270 + i)
				want := int32(0)
				for try := 0; ; try++ {
					want++
					if s, err := l577Ask(cs, id, mconnRoleFirst); s != "re:request" || err != nil {
						t.Fatal(s, err)
					}
					l606Empty(t, tbl)
					// l637: زیر فشار گاهی ایران، که همهٔ پاسخ را گرفته، پیش از Close خارج می‌بندد؛ آن
					// پایان «تمیز» نیست و نگه داشته نمی‌شود. شناسهٔ دیگر
					if a, _ := tbl.l620.getRec(id); a != nil || !on || try == 20 {
						break
					}
					id += 100
				}
				for range 2 { // زیراتصال دوم هم، اگر نخستین در قطع گم شد
					s, err := l577Ask(cs, id, role)
					if ok := s == "re:request" && err == nil; ok != on {
						t.Fatalf("کلید %v: %q %v", on, s, err)
					}
				}
				if got.Load() != want {
					t.Fatalf("مقصد %d درخواست دید", got.Load())
				}
				if v := l627Stat.live.Load(); v != live {
					t.Fatalf("رونوشت باز ماند: %d", v-live)
				}
			})
		}
	}
}

// l627Conn: اتصال خارج در جدول، با زیراتصالی که چیزی نمی‌رساند؛ fin: FIN ایران رسیده.
func l627Conn(tbl *mconnTable, id uint64, fin bool) *mConn {
	r, w := io.Pipe()
	mc := newMConnExit(id)
	tbl.create(id, mc)
	mc.attach(l606Hole{r, w}, mconnRoleFirst)
	if fin {
		mc.recvFin(0)
	}
	return mc
}

// تنها پاسخ کامل، کوچک و پس از FIN نگه داشته می‌شود؛ پاسخ بریده هرگز. شمارش حافظه تهی می‌شود.
func TestL627KeepsOnlyWhole(t *testing.T) {
	l627Keys(t, true)
	live := l627Stat.live.Load()
	for i, c := range []struct {
		name     string
		fin, cut bool
		noEOF    bool // Close بی EOF مقصد
		n        int
		cap      int64
		want     bool
	}{
		{"کامل", true, false, false, 40000, 1 << 20, true},
		{"بریده", true, true, false, 40000, 1 << 20, false},
		{"بسته بی پایان مقصد", true, false, true, 40000, 1 << 20, false},
		{"بی نیمه‌بستن", false, false, false, 40000, 1 << 20, false},
		{"بزرگ", true, false, false, l620ConnMax + 1, 1 << 20, false},
		{"سقف سراسری", true, false, false, 40000, 20000, false},
		{"تهی", true, false, false, 0, 1 << 20, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			oc := l620CapV.Swap(live + c.cap)
			defer l620CapV.Store(oc)
			tbl, id := newMConnTable(), uint64(6280+i)
			mc := l627Conn(tbl, id, c.fin)
			ans := randBytes(c.n, id)
			if err := xfer(mc, ans, 3000, 0); err != nil {
				t.Fatal(err)
			}
			if c.cut {
				mc.abort()
			} else if !c.noEOF {
				mc.CloseWrite()
			}
			mc.Close()
			tbl.remove(id, mc)
			if _, b := tbl.l620.getRec(id); (b != nil) != c.want || c.want && !bytes.Equal(b, ans) {
				t.Fatalf("نگه داشته: %d بایت، خواسته %v", len(b), c.want)
			}
			if tbl.l620Ghost(id) != nil {
				t.Fatal("جانشین raw برای اتصال records")
			}
			if v := l627Stat.live.Load(); v != live {
				t.Fatalf("رونوشت باز ماند: %d", v-live)
			}
		})
	}
}

// l627Tap: آنچه خارج روی زیراتصال می‌نویسد.
type l627Tap struct {
	l606Hole
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (h l627Tap) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.b.Write(p)
}

// زیراتصالی که پس از FIN خارج می‌پیوندد و بازپخش کامل می‌گیرد، FIN را هم می‌گیرد؛ بی بازپخش کامل نه.
func TestL627LateFin(t *testing.T) {
	for _, c := range []struct{ on, whole bool }{{false, true}, {true, true}, {true, false}} {
		t.Run(fmt.Sprint(c.on, c.whole), func(t *testing.T) {
			l627Keys(t, c.on)
			setHedge3(t, true)
			setLite(t, true)
			resetLiteBudget()
			tbl := newMConnTable()
			mc := l627Conn(tbl, 6290, false)
			defer mc.abort()
			ans := randBytes(1200, 6290)
			mc.mu.Lock()
			mc.early.until = time.Now().Add(time.Minute)
			mc.mu.Unlock()
			if _, err := mc.Write(ans); err != nil {
				t.Fatal(err)
			}
			mc.CloseWrite()
			if !c.whole {
				mc.mu.Lock()
				mc.earlyReleaseLocked()
				mc.mu.Unlock()
			}
			r, w := io.Pipe()
			tap := l627Tap{l606Hole{r, w}, new(sync.Mutex), new(bytes.Buffer)}
			mc.attach(tap, mconnRoleJoin)
			fin := append([]byte{mRecFin}, 0, 0, 0, 0, 0, 0, 1200>>8, 1200&255)
			has := func() bool {
				tap.mu.Lock()
				defer tap.mu.Unlock()
				return bytes.HasSuffix(tap.b.Bytes(), fin) && bytes.Contains(tap.b.Bytes(), ans)
			}
			for end := time.Now().Add(300 * time.Millisecond); !has() && time.Now().Before(end); {
				time.Sleep(2 * time.Millisecond)
			}
			if has() != (c.on && c.whole) {
				t.Fatalf("FIN روی زیراتصال دیررس: %v", has())
			}
		})
	}
}

// زیراتصال نخست پشت نویسندهٔ لینک خاموش: بی کلید تا مرگ لینک می‌ماند (۱۸ از ۱۳۵ شکست قطع)؛ با کلید
// روی لینک شنیده‌شده باز می‌شود و لینک خاموش هیچ سرآیندی نمی‌گیرد.
func TestL627FirstOpenMoves(t *testing.T) {
	setL576(t, false)
	setLite(t, true)
	of := l627First.Load()
	t.Cleanup(func() { l627First.Store(of) })
	for _, on := range []bool{false, true} {
		setL590(t, true, 0)
		l627First.Store(on)
		dark, live := newL576Link("b"), newL576Link("c")
		dark.mtr.rttMicros.Store(60_000)
		dark.gate, dark.syn = make(chan struct{}), true
		lm, add := l576Pool(dark, live)
		l576Silence(dark.mtr, 50*time.Millisecond)
		l576Hear(t, live.mtr)
		live.mtr.l627Ack.Store(ctrlNow() + int64(time.Minute))
		ctx, cancel := context.WithCancel(context.Background())
		e := &mconnEdge{ctx: ctx, lm: lm, port: 443, id: 11}
		ch := l576Go(e, nil)
		mWaitFor(t, "باز کردن روی لینک خاموش", time.Second, func() bool { return dark.opens.Load() == 1 })
		add()
		select {
		case r := <-ch:
			if !on || r.err != nil || r.key != Link(live) {
				t.Fatalf("کلید %v: لینک %v خطا %v", on, r.key, r.err)
			}
			if !e.first || e.opened != 1 {
				t.Fatalf("first %v opened %d", e.first, e.opened)
			}
			defer r.s.Close()
		case <-time.After(1500 * time.Millisecond):
			if on {
				t.Fatal("هنوز معلق است")
			}
		}
		close(dark.gate)
		if on {
			mWaitFor(t, "پایان باز کردن رهاشده", 2*time.Second, func() bool { return dark.eofs.Load() == 1 })
			if dark.headers.Load() != 0 || live.headers.Load() != 1 {
				t.Fatalf("سرآیند: خاموش %d زنده %d", dark.headers.Load(), live.headers.Load())
			}
		} else if r := <-ch; r.err == nil {
			r.s.Close()
		}
		cancel()
	}
}

// اتصال نیمه‌بستهٔ منتظر پاسخ: نوبت بعدی دارد، و FIN بی بایت‌های پیش از آن جلوی باز شدن را نمی‌گیرد.
func TestL627HalfClosedLooks(t *testing.T) {
	ol, os := l627Look.Load(), b449DarkSilent
	t.Cleanup(func() { l627Look.Store(ol); b449DarkSilent = os })
	setLite(t, true)
	b449DarkSilent = func(*msub) bool { return true }
	for _, on := range []bool{false, true} {
		l627Look.Store(on)
		r, w := io.Pipe()
		m, err := newMConnIran(6300, func(mPlane, []any) (mSub, any, error) {
			if r == nil {
				return nil, nil, errMConnNoLink
			}
			s := l606Hole{r, w}
			r = nil
			return s, 1, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		m.Write([]byte("request"))
		m.CloseWrite()
		look := func(age time.Duration) (time.Duration, bool) {
			m.mu.Lock()
			defer m.mu.Unlock()
			now := time.Now()
			m.subs[0].lastRecv.Store(monoNano(now.Add(-age)))
			m.lightOpening, m.b449DarkRx, m.lightRetryAt = false, 0, time.Time{}
			d := m.b449DarkOpenLocked(m.subs, now)
			return d, m.lightOpening
		}
		if d, _ := look(0); (d > 0) != on {
			t.Fatalf("کلید %v: نوبت پس از پیوستن %v", on, d)
		}
		if d, _ := look(b449DarkRecent + time.Second); d != 0 {
			t.Fatalf("کلید %v: نوبت پس از مهلت %v", on, d)
		}
		m.recvFin(500) // پاسخ ۵۰۰ بایتی روی لینک تاریک مانده
		if _, o := look(2 * time.Second); o != on {
			t.Fatalf("کلید %v: باز شدن با FIN ناتمام %v", on, o)
		}
		m.r.mu.Lock()
		m.r.next = 500
		m.r.mu.Unlock()
		if d, o := look(2 * time.Second); o || d != 0 {
			t.Fatalf("کلید %v: پاسخ کامل است، باز شدن %v نوبت %v", on, o, d)
		}
		m.abort()
	}
}

// l627Kept: پاسخ نگه‌داشته‌ای با نشان ACK هزار؛ wrote: زیراتصال همهٔ پاسخ را نوشته.
func l627Kept(t *testing.T, st *l620Store, id uint64, wrote bool, ack func(*net.TCPConn) (linkAck, bool)) (*l620Ans, *msub) {
	l627Keys(t, true)
	oa := l627Ack.Load()
	t.Cleanup(func() { l627Ack.Store(oa) })
	l627Ack.Store(true)
	tc := new(net.TCPConn)
	st.mark = func(*msub) (*net.TCPConn, uint64) { return tc, 1000 }
	st.min, st.life, st.ack = time.Minute, time.Hour, ack
	s := &msub{m: newMConnExit(id)}
	t.Cleanup(s.m.abort) // l637: حلقهٔ manage باز می‌ماند و waitConnLoops هر آزمون بعدی را تا سقفش نگه می‌داشت
	if wrote {
		s.wrHi = 5
	}
	a := &l620Ans{id: id, at: time.Now(), data: []byte("reply"), rec: true, sub: s}
	st.put(a)
	st.l627Mark(a)
	return a, s
}

// پاسخ دوباره تنها با سند نرسیدن: هر حالت سند، و کران صبر.
func TestL627AckProof(t *testing.T) {
	at := func(acked uint64, srtt time.Duration, loss bool) linkAck {
		return linkAck{srtt: srtt, acked: acked, unacked: 1, rtoLoss: loss}
	}
	for i, c := range []struct {
		name     string
		wrote    bool
		ack      func(age time.Duration) (linkAck, bool)
		want     bool // دوباره برود
		min, max time.Duration
	}{
		{"رسیده", true, func(time.Duration) (linkAck, bool) { return at(1000, 0, false), true }, false, 0, 200 * time.Millisecond},
		{"در راه و سپس رسیده", true, func(d time.Duration) (linkAck, bool) {
			if d > 80*time.Millisecond {
				return at(1000, 0, false), true
			}
			return at(999, 0, false), true
		}, false, 80 * time.Millisecond, 380 * time.Millisecond},
		{"نرسیده تا مهلت", true, func(time.Duration) (linkAck, bool) { return at(999, 0, false), true }, true, l627WaitMin, l627WaitMin + 300*time.Millisecond},
		{"srtt بلند، کران", true, func(time.Duration) (linkAck, bool) { return at(999, 9*time.Second, false), true }, true, l627WaitMax, l627WaitMax + 300*time.Millisecond},
		{"RTO پیاپی", true, func(time.Duration) (linkAck, bool) { return at(999, 0, true), true }, true, 0, 200 * time.Millisecond},
		{"لینک بسته", true, func(time.Duration) (linkAck, bool) { return linkAck{}, false }, true, 0, 200 * time.Millisecond},
		{"نوشته نشده", false, func(time.Duration) (linkAck, bool) { return at(5000, 0, false), true }, true, l627WaitMin, l627WaitMin + 300*time.Millisecond},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, t0 := new(l620Store), time.Now()
			a, _ := l627Kept(t, st, uint64(6400+i), c.wrote, func(*net.TCPConn) (linkAck, bool) { return c.ack(time.Since(t0)) })
			got, d := st.l627Lost(a, nil), time.Since(t0)
			if got != c.want || d < c.min || d > c.max {
				t.Fatalf("دوباره %v پس از %v", got, d)
			}
			if b, _ := st.getRec(a.id); (b != nil) != c.want {
				t.Fatal("پاسخ رسیده در انبار ماند، یا نرسیده رفت")
			}
		})
	}
}

// نوشته‌شدن دیرتر از پایان: نشان همان‌گاه گرفته می‌شود. زیراتصال بی لینک شناخته: بی سند، دوباره می‌رود.
// زیراتصالی که در این میان بسته شد: پایان صبر. همه زیر race با جارو.
func TestL627AckLate(t *testing.T) {
	st := new(l620Store)
	a, s := l627Kept(t, st, 6410, false, func(*net.TCPConn) (linkAck, bool) { return linkAck{acked: 1000}, true })
	go func() {
		time.Sleep(60 * time.Millisecond)
		s.m.mu.Lock()
		s.wrHi = 5
		s.m.mu.Unlock()
	}()
	go st.run()
	if st.l627Lost(a, nil) {
		t.Fatal("پاسخ رسیده دوباره رفت")
	}
	st = new(l620Store)
	a, _ = l627Kept(t, st, 6411, false, nil)
	die := make(chan struct{})
	close(die)
	if st.l627Lost(a, die) {
		t.Fatal("زیراتصال بسته")
	}
	st.mark = func(*msub) (*net.TCPConn, uint64) { return nil, 0 }
	a.sub.m.mu.Lock()
	a.sub.wrHi = 5
	a.sub.m.mu.Unlock()
	if !st.l627Lost(a, nil) {
		t.Fatal("بی سند رسیدن دوباره نرفت")
	}
}

// جارو: پاسخ records تنها با ACK تا نشان رها می‌شود، نه با صف تهی لینک.
func TestL627SweepStrict(t *testing.T) {
	st := new(l620Store)
	var acked atomic.Uint64
	acked.Store(999)
	a, _ := l627Kept(t, st, 6420, true, func(*net.TCPConn) (linkAck, bool) { return linkAck{acked: acked.Load()}, true })
	st.mu.Lock()
	st.min = 0
	st.mu.Unlock()
	st.run()
	if b, _ := st.getRec(a.id); b == nil {
		t.Fatal("بی سند رها شد")
	}
	acked.Store(1000)
	st.run()
	if b, _ := st.getRec(a.id); b != nil {
		t.Fatal("با سند رها نشد")
	}
}

// تا پایان: زیراتصال دیررس پاسخ رسیده همان راه بی کلید را می‌رود و مقصد درخواست دوم نمی‌بیند.
func TestL627LateSubAcked(t *testing.T) {
	for _, reached := range []bool{true, false} {
		l627Keys(t, true)
		cs, tbl, got := l577Exit(t)
		tbl.l620.mark = func(*msub) (*net.TCPConn, uint64) { return new(net.TCPConn), 1000 }
		tbl.l620.min, tbl.l620.life = 3*time.Second, 10*time.Second
		tbl.l620.ack = func(*net.TCPConn) (linkAck, bool) {
			if reached {
				return linkAck{acked: 1000}, true
			}
			return linkAck{acked: 1}, true
		}
		if s, err := l577Ask(cs, 6430, mconnRoleFirst); s != "re:request" || err != nil {
			t.Fatal(s, err)
		}
		l606Empty(t, tbl)
		s, err := l577Ask(cs, 6430, mconnRoleHedge)
		if (s == "re:request" && err == nil) == reached {
			t.Fatalf("رسیده %v: %q %v", reached, s, err)
		}
		if got.Load() != 1 {
			t.Fatalf("مقصد %d درخواست دید", got.Load())
		}
	}
}

// قطع تنها ایران->خارج: لینک دیگر می‌شنود ولی تأییدی نمی‌گیرد. با HS2_L627_ACKDST گشایش نخست به آن نمی‌رود، و
// با نخستین تأیید تازه می‌رود؛ بی کلید همان دم می‌رود.
func TestL627AckDst(t *testing.T) {
	setL576(t, false)
	setLite(t, true)
	of, oa := l627First.Load(), l627AckDst.Load()
	t.Cleanup(func() { l627First.Store(of); l627AckDst.Store(oa) })
	l627First.Store(true)
	for _, on := range []bool{false, true} {
		setL590(t, true, 0)
		l627AckDst.Store(on)
		dark, live := newL576Link("b"), newL576Link("c")
		dark.mtr.rttMicros.Store(60_000)
		dark.gate, dark.syn = make(chan struct{}), true
		lm, add := l576Pool(dark, live)
		l576Silence(dark.mtr, 50*time.Millisecond)
		l576Hear(t, live.mtr)
		live.mtr.l627Ack.Store(dark.mtr.lastRd.Load() - 1) // واپسین تأیید پیش از خاموشی مبدأ
		skip0 := l627Stat.ackSkip.Load()
		ctx, cancel := context.WithCancel(context.Background())
		e := &mconnEdge{ctx: ctx, lm: lm, port: 443, id: 11}
		ch := l576Go(e, nil)
		mWaitFor(t, "باز کردن روی لینک خاموش", time.Second, func() bool { return dark.opens.Load() == 1 })
		add()
		var r l576Res
		select {
		case r = <-ch:
			if on {
				t.Fatal("به لینکی بی تأیید تازه رفت")
			}
		case <-time.After(1200 * time.Millisecond):
			if !on {
				t.Fatal("بی کلید معلق ماند")
			}
			if l627Stat.ackSkip.Load() == skip0 || live.opens.Load() != 0 {
				t.Fatalf("ackdst %d گشایش %d", l627Stat.ackSkip.Load()-skip0, live.opens.Load())
			}
			live.mtr.l627Ack.Store(ctrlNow() + int64(time.Minute))
			select {
			case r = <-ch:
			case <-time.After(1500 * time.Millisecond):
				t.Fatal("پس از تأیید تازه جابه‌جا نشد")
			}
		}
		if r.err != nil || r.key != Link(live) {
			t.Fatalf("لینک %v خطا %v", r.key, r.err)
		}
		r.s.Close()
		close(dark.gate)
		mWaitFor(t, "پایان رهاشده", 2*time.Second, func() bool { return dark.eofs.Load() == 1 })
		if dark.headers.Load() != 0 {
			t.Fatal("سرآیند روی لینک خاموش رفت")
		}
		cancel()
	}
}
