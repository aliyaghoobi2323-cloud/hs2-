package engine

import (
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func setL590(t *testing.T, join bool, one int32) {
	oj, oo := l590Join.Load(), l590OneIP.Load()
	l590Join.Store(join)
	l590OneIP.Store(one)
	l576Sec.Store(0)
	t.Cleanup(func() { l590Join.Store(oj); l590OneIP.Store(oo) })
}

// پیوستن معلق روی پیوند خاموش: بی کلید می‌ماند؛ با کلید پس از حدود ۳۰۰ ms روی
// پیوند شنیده‌شده تکرار می‌شود، از نشانی دیگر یا (تک‌نشانی) از همان نشانی. پیوند
// خاموش سرآیندی نمی‌گیرد و باز کردن رهاشده پس از بازگشت نویسنده تمام می‌شود.
func TestL590JoinWaitMoves(t *testing.T) {
	setL576(t, false)
	for _, c := range []struct {
		on    bool
		host  string
		avoid []any
	}{{false, "c", nil}, {true, "c", nil}, {true, "b", nil}, {false, "c", []any{hedgeMark{}}}, {true, "c", []any{hedgeMark{}}}, {true, "c", []any{l507Mark{host: "c"}}}} {
		setL590(t, c.on, 0)
		dark, live := newL576Link("b"), newL576Link(c.host)
		dark.mtr.rttMicros.Store(60_000)
		dark.gate, dark.syn = make(chan struct{}), true
		lm, add := l576Pool(dark, live)
		l576Silence(dark.mtr, 50*time.Millisecond)
		l576Hear(t, live.mtr)
		ctx, cancel := context.WithCancel(context.Background())
		e := &mconnEdge{ctx: ctx, lm: lm, port: 443, id: 9, first: true}
		t0, ling := time.Now(), l590Stat.linger.Load()
		ch := l576Go(e, c.avoid)
		mWaitFor(t, "باز کردن روی پیوند خاموش", time.Second, func() bool { return dark.opens.Load() == 1 })
		add()
		select {
		case r := <-ch:
			if !c.on || r.err != nil || r.key != Link(live) {
				t.Fatalf("%+v: key %v err %v", c, r.key, r.err)
			}
			if d := time.Since(t0); d < 200*time.Millisecond || d > 550*time.Millisecond {
				t.Fatalf("%+v: جابه‌جایی پس از %v", c, d)
			}
			if l590Stat.linger.Load() != ling+1 {
				t.Fatalf("linger %d", l590Stat.linger.Load()-ling)
			}
			defer r.s.Close()
		case <-time.After(1500 * time.Millisecond):
			if c.on {
				t.Fatalf("%+v: هنوز معلق است", c)
			}
		}
		close(dark.gate)
		if c.on {
			mWaitFor(t, "پایان باز کردن رهاشده", 2*time.Second, func() bool { return dark.eofs.Load() == 1 && l590Stat.linger.Load() == ling })
			if dark.headers.Load() != 0 || live.headers.Load() != 1 {
				t.Fatalf("سرآیند: خاموش %d زنده %d", dark.headers.Load(), live.headers.Load())
			}
		} else if r := <-ch; r.err == nil {
			r.s.Close()
		}
		cancel()
	}
}

// ONEIP: نشانی ایران دیگر هست: بی تغییر؛ نیست: پیوند شنیده‌شده، اول از نشانی
// خارج دیگر؛ هیچ: رها. پیوندهای کنارگذاشته (خاموش) برنمی‌گردند.
func TestL590RescueAvoid(t *testing.T) {
	mk := func(path string, age time.Duration) (*managedLink, *l576Link) {
		l := newL576Link("a")
		l.mtr.path = path
		l.mtr.lastRd.Store(ctrlNow() - int64(age))
		return &managedLink{link: l, mtr: l.mtr}, l
	}
	dark, dl := mk("a>x", time.Second)
	same, _ := mk("a>x", 0)
	ext, _ := mk("a>y", 0)
	old, _ := mk("a>y", time.Second)
	other, _ := mk("b>x", time.Second)
	base := []any{avoidKey(dl), callStuckMark{path: "a>x"}, rescueJoinMark{}}
	for i, c := range []struct {
		links []*managedLink
		place bool
		want  *managedLink
		give  bool
	}{
		{[]*managedLink{dark, same, other}, true, nil, false},
		{[]*managedLink{dark, same, ext, old}, true, ext, false},
		{[]*managedLink{dark, same, old}, true, same, false},
		{[]*managedLink{dark, old}, true, nil, true},
		{[]*managedLink{dark, same, ext}, false, nil, true},
	} {
		lm := mcManager()
		lm.links = c.links
		out, give := lm.l590RescueAvoid(base, []any{Link(dl)}, c.place)
		if give != c.give {
			t.Fatalf("%d: give %v", i, give)
		}
		if c.want == nil {
			if len(out) != len(base) {
				t.Fatalf("%d: فهرست عوض شد", i)
			}
			continue
		}
		skip := l480SkipSet(out)
		for _, ml := range c.links {
			if skip[avoidKey(ml.link)] == (ml == c.want) {
				t.Fatalf("%d: گزینش نادرست، %s", i, mlPath(ml))
			}
		}
		if _, _, ok := takeCallStuckMark(out); ok {
			t.Fatalf("%d: نشان مسیر ماند", i)
		}
	}
}

// نجات تک‌نشانی بی پیوند شنیده‌شده: بی کلید باز کردن منتظر lightOpening را نگه
// می‌دارد؛ با کلید چیزی باز نمی‌شود، lightOpening آزاد است، و همین که پیوندی
// شنیده شد نگاه بعدی l573 نجات می‌دهد و پاسخ می‌رسد.
func TestL590GiveUpFreesLightOpening(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{false: "off", true: "on"}[on], func(t *testing.T) {
			one := int32(0)
			if on {
				one = 1
			}
			setL590(t, false, one)
			var dark Link
			withL573(t, true, func(s *msub) bool { return s.key == any(dark) })
			dl, other := newL576Link("a"), newL576Link("a")
			dark = dl
			lm, add := l576Pool(dl, other)
			add()
			l576Silence(dl.mtr, time.Second)
			l576Silence(other.mtr, time.Second)
			exit := newMConnExit(5901)
			exit.mu.Lock()
			exit.rscFresh = true
			exit.mu.Unlock()
			var opens atomic.Int64
			hold := make(chan struct{})
			iran, err := newMConnIran(5901, func(p mPlane, avoid []any) (mSub, any, error) {
				a, b := net.Pipe()
				ia, eb := newTSub(a), newTSub(b)
				if opens.Add(1) == 1 {
					go io.Copy(io.Discard, eb)
					return &mconnSub{stream: ia, raw: true, plane: p, release: func() {}, edge: &mconnEdge{lm: lm}}, Link(dl), nil
				}
				if !on { // انتظار mconnNextWait و شکست، مانند تونل تک‌مسیر
					<-hold
					return nil, nil, errMConnNoLink
				}
				exit.attach(eb, mconnRoleJoin)
				return ia, Link(other), nil
			})
			if err != nil {
				t.Fatal(err)
			}
			iran.rescueEnable()
			iran.l573Arm()
			closeAtEnd(t, iran, exit)
			req, resp := randBytes(300, 1), randBytes(1024, 2)
			if _, err := iran.Write(req); err != nil {
				t.Fatal(err)
			}
			light := func() bool { iran.mu.Lock(); defer iran.mu.Unlock(); return iran.lightOpening }
			none := l590Stat.none.Load()
			if !on {
				mWaitFor(t, "باز کردن منتظر", 2*time.Second, func() bool { return opens.Load() == 2 })
				time.Sleep(300 * time.Millisecond)
				if !light() {
					t.Fatal("بی کلید: lightOpening آزاد است، عیب بازسازی نشد")
				}
				close(hold)
				mWaitFor(t, "پایان نجات ناکام", 2*time.Second, func() bool { return !light() })
				return
			}
			mWaitFor(t, "رها کردن", 2*time.Second, func() bool { return l590Stat.none.Load() > none })
			mWaitFor(t, "آزاد شدن lightOpening", 50*time.Millisecond, func() bool { return !light() })
			if opens.Load() != 1 {
				t.Fatalf("%d باز کردن", opens.Load())
			}
			l576Hear(t, other.mtr)
			go func() {
				if readN(exit, req) == nil {
					exit.Write(resp)
				}
			}()
			done := make(chan error, 1)
			go func() { done <- readN(iran, resp) }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("پس از شنیده شدن پیوند پاسخی نیامد")
			}
		})
	}
}

// HS2_L590_ONEIP=0 باید خاموش کند؛ envIntDef صفر را نادیده می‌گیرد.
func TestL590OneIPKeyZero(t *testing.T) {
	for v, want := range map[string]int{"": 1, "0": 0, "1": 1, "2": 2} {
		t.Setenv("HS2_L590_ONEIP", v)
		if got := envIntDefZero("HS2_L590_ONEIP", 1); got != want {
			t.Fatalf("%q: %d، انتظار %d", v, got, want)
		}
	}
}
