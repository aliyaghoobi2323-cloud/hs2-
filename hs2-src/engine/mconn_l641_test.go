package engine

import (
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func l641Set(t *testing.T, on, pinned, peerOK bool) {
	o, h := l641First.Load(), l641PinnedHook.Load()
	t.Cleanup(func() { l641First.Store(o); l641PinnedHook.Store(h) })
	l641First.Store(on)
	f := func(*mConn) (bool, bool) { return pinned, peerOK }
	l641PinnedHook.Store(&f)
}

func l641TombSet(t *testing.T, d time.Duration) {
	o := l502TombFor
	t.Cleanup(func() { l502TombFor = o })
	l502TombFor = d
}

// نقش تنها وقتی عوض می‌شود که هیچ نشانه‌ای از شناختن اتصال در خارج نیست، اتصال به نمونهٔ خارج سنجاق
// است و آن نسخه سنگ‌قبر دارد.
func TestL641Mark(t *testing.T) {
	om := darkcallMarksP.Load()
	t.Cleanup(func() { darkcallMarksP.Store(om) })
	for _, c := range []struct {
		name            string
		on, pinned, old bool
		set             func(*mConn)
		consumed        uint32
		want            bool
	}{
		{name: "خاموش", pinned: true},
		{name: "روشن", on: true, pinned: true, want: true},
		{name: "بی سنجاق", on: true},
		{name: "خارج کهنه", on: true, pinned: true, old: true},
		{name: "بایت رسیده", on: true, pinned: true, set: func(m *mConn) { m.r.next = 1 }},
		{name: "بایت بی‌ترتیب", on: true, pinned: true, set: func(m *mConn) { m.r.ooo = []rchunk{{}} }},
		{name: "FIN خارج", on: true, pinned: true, set: func(m *mConn) { m.peerFin = true }},
		{name: "خارج خوانده", on: true, pinned: true, consumed: 12},
		{name: "بی hedge", on: true, pinned: true, set: func(m *mConn) { m.h3 = false }},
		{name: "سوی خارج", on: true, pinned: true, set: func(m *mConn) { m.iran = false }},
	} {
		l641Set(t, c.on, c.pinned, !c.old)
		darkcallMarksSet(func(*msub) (uint32, uint32, bool) { return 20, c.consumed, true })
		m := &mConn{iran: true, h3: true, subs: []*msub{{}}}
		if c.set != nil {
			c.set(m)
		}
		base := append(make([]any, 0, 4), "k1")
		if got := m.l641MarkLocked(base); hasHedgeMark(got) != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// سنجاق واقعی: بی HS2_ZDU، با نمونهٔ ناشناخته، و با نسخهٔ بی capExtIdleGo نقش عوض نمی‌شود؛ و وقتی از
// نمونهٔ سنجاق‌شده لینکی نمانده باز کردن با نشان hedge روی پروسهٔ تازه هرگز انجام نمی‌شود.
func TestL641PinnedInstance(t *testing.T) {
	setHedge3(t, true)
	setZDU(t, true)
	lm, ls := zduPool(2, 0)
	e := zduNewEdge(lm, 6410)
	s, key, err := e.open(planeLight, nil)
	if err != nil {
		t.Fatal(err)
	}
	m := &mConn{iran: true, h3: true, subs: []*msub{{rw: s, key: key}}}
	look := func() [2]bool { a, b := m.l641PeerLocked(); return [2]bool{a, b} }
	if v := look(); v != [2]bool{true, false} {
		t.Fatalf("خارج بی capExtIdleGo: %v", v)
	}
	for _, l := range ls {
		pi := *l.mtr.peerInfo.Load()
		pi.Ext |= capExtLiteHedge | capExtIdleGo
		l.mtr.peerInfo.Store(&pi)
	}
	if v := look(); v != [2]bool{true, true} {
		t.Fatalf("سنجاق: %v", v)
	}
	zduOn.Store(false)
	if v := look(); v[0] {
		t.Fatal("بی ZDU سنجاق شمرده شد")
	}
	zduOn.Store(true)
	nl := []*mcLink{zduLink(zduInstNew), zduLink(zduInstNew)}
	for _, l := range nl {
		pi := *l.mtr.peerInfo.Load()
		pi.Ext |= capExtLiteHedge | capExtIdleGo
		l.mtr.peerInfo.Store(&pi)
	}
	zduAddLinks(lm, nl...)
	if s2, k2, err := e.open(planeLight, []any{hedgeMark{}}); err != nil || linkZDUInst(k2.(Link)) != zduInstOld {
		t.Fatalf("با هر دو نمونه: %v %v", k2, err)
	} else {
		s2.Close()
	}
	zduDropInst(lm, zduInstOld)
	if _, k2, err := e.open(planeLight, []any{hedgeMark{}}); err == nil {
		t.Fatalf("نقش first-or-join به پروسهٔ دیگری رفت: %v", k2)
	}
	if on, _ := zduStreamsOn(nl, zduInstNew); on != 0 {
		t.Fatalf("%d جریان روی نمونهٔ تازه", on)
	}
}

// l641Tap: زیراتصال روی لینک خاموش؛ آنچه ایران نوشت برای رسیدن دیررس می‌ماند.
type l641Tap struct {
	l606Hole
	mu *sync.Mutex
	b  *[]byte
}

func (h l641Tap) Write(p []byte) (int, error) {
	h.mu.Lock()
	*h.b = append(*h.b, p...)
	h.mu.Unlock()
	return len(p), nil
}

// LOST/N سر تا سر: first و hedge روی لینک خاموش، جایگزین l511 روی لینک زنده. بی کلید خارج پس از
// mconnJoinWait رد می‌کند؛ با کلید پاسخ می‌آید. سپس first و hedge با همان بایت‌ها دیر می‌رسند: هنگام زنده
// بودن اتصال، درست پس از پایان، و پس از عمر سنگ‌قبر کنونی ولی در عمر بلند. مقصد همیشه یک درخواست.
func TestL641LostN(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprint(on), func(t *testing.T) { l641LostN(t, on) })
	}
}

func l641LostN(t *testing.T, on bool) {
	l606Keys(t, true)
	setHedge3(t, true)
	setLite(t, true)
	resetLiteBudget()
	l641Set(t, on, true, true)
	oj, ol, o5, oe, of, on1 := mconnJoinWait, l511On.Load(), l502On.Load(), l501On.Load(), l499FirstRescueOn.Load(), l597Lone.Load()
	hs := l511SilentHook.Load()
	t.Cleanup(func() {
		mconnJoinWait = oj
		l511On.Store(ol)
		l502On.Store(o5)
		l501On.Store(oe)
		l499FirstRescueOn.Store(of)
		l597Lone.Store(on1)
		l511SilentHook.Store(hs)
	})
	mconnJoinWait = 100 * time.Millisecond
	l511On.Store(true)
	l502On.Store(false) // تنها جایگزین l511
	l501On.Store(false)
	cs, tbl, got := l577Exit(t)
	id := uint64(6411)
	var mu sync.Mutex
	var late [][]byte
	var n atomic.Int32
	m, err := newMConnIran(id, func(p mPlane, avoid []any) (mSub, any, error) {
		k := int(n.Add(1))
		_, hedge := takeHedgeMark(avoid)
		if k <= 2 {
			role := mconnRoleFirst
			if k == 2 {
				role = mconnRoleHedge
			}
			mu.Lock()
			late = append(late, mconnHeader(0, id, role))
			b := &late[len(late)-1]
			mu.Unlock()
			r, w := io.Pipe()
			return l641Tap{l606Hole{r, w}, &mu, b}, k, nil
		}
		role := mconnRoleJoin
		if hedge {
			role = mconnRoleHedge
		}
		st, err := cs.OpenStream()
		if err != nil {
			return nil, nil, err
		}
		st.Write(mconnHeader(0, id, role))
		return &mconnSub{stream: st, release: func() {}}, k, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	mWaitFor(t, "hedge", 2*time.Second, func() bool { return liveSubs(m) == 2 })
	h := func(s *msub, _ int64) bool { k, _ := s.key.(int); return k <= 2 }
	l511SilentHook.Store(&h)
	m.Write([]byte("request"))
	mWaitFor(t, "جایگزین l511", 5*time.Second, func() bool { return n.Load() >= 3 })
	if !on {
		time.Sleep(500 * time.Millisecond)
		m.abort()
		if got.Load() != 0 {
			t.Fatalf("بی کلید مقصد %d درخواست دید", got.Load())
		}
		return
	}
	mWaitFor(t, "ساخته شدن اتصال در خارج", 2*time.Second, func() bool { return tbl.peek(id) != nil })
	mu.Lock()
	copies := [][]byte{append([]byte(nil), late[0]...), append([]byte(nil), late[1]...)}
	mu.Unlock()
	send := func() {
		for _, b := range copies {
			st, err := cs.OpenStream()
			if err != nil {
				t.Fatal(err)
			}
			st.Write(b)
			defer st.Close()
		}
		time.Sleep(50 * time.Millisecond)
	}
	send() // اتصال زنده است: می‌پیوندند
	m.CloseWrite()
	res := make(chan string, 1)
	go func() { b, _ := io.ReadAll(m); res <- string(b) }()
	select {
	case s := <-res:
		if s != "re:request" {
			t.Fatalf("پاسخ %q", s)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("پاسخ نیامد")
	}
	m.Close()
	l606Empty(t, tbl)
	send() // پس از پایان: سنگ‌قبر
	time.Sleep(300 * time.Millisecond)
	send()
	if got.Load() != 1 {
		t.Fatalf("مقصد %d درخواست دید", got.Load())
	}
}

// هم‌زمان رسیدن first، hedge و جایگزین برای یک شناسه، به هر ترتیب: تنها یک اتصال و یک مقصد.
func TestL641RaceOneTarget(t *testing.T) {
	l606Keys(t, true)
	cs, tbl, got := l577Exit(t)
	const N = 60
	var wg sync.WaitGroup
	for i := range N {
		id := uint64(641000 + i)
		for j, role := range []byte{mconnRoleFirst, mconnRoleHedge, mconnRoleHedge, mconnRoleJoin} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				time.Sleep(time.Duration((i*7+j*13)%5) * time.Millisecond)
				st, err := cs.OpenStream()
				if err != nil {
					t.Error(err)
					return
				}
				defer st.Close()
				b := mconnHeader(0, id, role)
				c := getChunkN(mRecData, mDataHdr+3)
				copy(c.buf[mDataHdr:], "req")
				c.buf[9], c.buf[10] = 0, 3
				c.setOff(0)
				b = append(b, c.wire()...)
				f := getChunk(mRecFin)
				f.setOff(3)
				st.Write(append(b, f.wire()...))
				st.SetReadDeadline(time.Now().Add(3 * time.Second))
				io.ReadAll(st)
			}()
		}
	}
	wg.Wait()
	l606Empty(t, tbl)
	if got.Load() != N {
		t.Fatalf("%d درخواست برای %d اتصال", got.Load(), N)
	}
}

// l638: زیراتصال first یا hedge که پس از عمر سنگ‌قبر برسد مقصد را دوباره باز می‌کرد (زمان‌ها یک‌صدم:
// سنگ‌قبر ۳۰۰ ms، رسیدن دوم ۶۵۰ ms پس از پایان)؛ با عمر بلند رد می‌شود.
func TestL641TombOutlivesLink(t *testing.T) {
	for _, c := range []struct {
		tomb time.Duration
		want int32
	}{{300 * time.Millisecond, 2}, {time.Second, 1}} {
		for i, role := range []byte{mconnRoleFirst, mconnRoleHedge} {
			t.Run(fmt.Sprint(c.tomb, "/role", role), func(t *testing.T) {
				l606Keys(t, true)
				l641TombSet(t, c.tomb)
				cs, tbl, got := l577Exit(t)
				id := uint64(6412 + i)
				if s, err := l577Ask(cs, id, mconnRoleHedge); s != "re:request" || err != nil {
					t.Fatal(s, err)
				}
				l606Empty(t, tbl)
				time.Sleep(650 * time.Millisecond)
				l577Ask(cs, id, role)
				if got.Load() != c.want {
					t.Fatalf("مقصد %d درخواست دید، انتظار %d", got.Load(), c.want)
				}
			})
		}
	}
	if l641TombFor < 2*(quietSilent+quietWatchTick) || l641TombFor < 2*(quietSessTimeout+quietWatchTick) {
		t.Fatal("سنگ‌قبر کوتاه‌تر از عمر لینک خاموش در خارج")
	}
}
