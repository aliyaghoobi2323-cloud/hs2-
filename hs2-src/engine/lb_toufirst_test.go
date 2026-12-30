package engine

import (
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func touFirstSet(t *testing.T, on bool) {
	o, f, u := touFirstOn, touStat.fall.Load(), touStat.udp.Load()
	t.Cleanup(func() { touFirstOn = o; touStat.fall.Store(f); touStat.udp.Store(u) })
	touStat.udp.Store(0)
	touFirstOn = on
	touStat.fall.Store(1)
}

// نقش و مانع: چه وقت first-or-join، چه وقت join ساده، چه وقت هیچ.
func TestTouFirstVerdict(t *testing.T) {
	om := darkcallMarksP.Load()
	t.Cleanup(func() { darkcallMarksP.Store(om) })
	for _, c := range []struct {
		name            string
		off, unpin, old bool
		consumed        uint32
		set             func(*mConn)
		want            touFirst
	}{
		{name: "تازه", want: touFirstYes},
		{name: "خاموش", off: true},
		{name: "بایت رسیده", set: func(m *mConn) { m.r.next = 1 }},
		{name: "بایت بی‌ترتیب", set: func(m *mConn) { m.r.ooo = []rchunk{{}} }},
		{name: "خارج خوانده", consumed: 12},
		{name: "خارج تنها join منتظر را خوانده", consumed: 12, set: func(m *mConn) { m.subs[0].rw = &mconnSub{plainJoin: true} }, want: touFirstYes},
		{name: "خام", set: func(m *mConn) { m.rawBorn = time.Now() }},
		{name: "سوی خارج", set: func(m *mConn) { m.iran = false }},
		{name: "بی سنجاق", unpin: true, want: touFirstNo},
		{name: "خارج کهنه", old: true, want: touFirstNo},
		{name: "بیش از سقف بازپخش", set: func(m *mConn) { m.sendOff = l584Bytes + 1 }, want: touFirstNo},
		{name: "تکه‌ها نگه داشته نشده", set: func(m *mConn) { m.sendOff = 9; m.dupOff = true }, want: touFirstNo},
	} {
		touFirstSet(t, !c.off)
		l641Set(t, false, !c.unpin, !c.old)
		darkcallMarksSet(func(*msub) (uint32, uint32, bool) { return 20, c.consumed, true })
		m := &mConn{iran: true, mode: planeLight, subs: []*msub{{}}}
		if c.set != nil {
			c.set(m)
		}
		if got := m.touFirstLocked(); got != c.want {
			t.Errorf("%s: %d", c.name, got)
		}
		base := []any{"k"}
		if _, mk := takeTouFirstMark(m.touFirstMarkLocked(base)); mk != (c.want == touFirstYes) {
			t.Errorf("%s: نشان %v", c.name, mk)
		}
		if _, mk := takeTouFirstMark(m.touFirstMarkLocked([]any{hedgeMark{}})); mk {
			t.Errorf("%s: دو نشان", c.name)
		}
		touStat.fall.Store(0)
		if _, mk := takeTouFirstMark(m.touFirstMarkLocked(base)); mk {
			t.Errorf("%s: نشان بی حامل UDP", c.name)
		}
		touStat.udp.Store(1) // پیش از آنکه مرگ حامل دانسته شود
		if _, mk := takeTouFirstMark(m.touFirstMarkLocked(base)); mk != (c.want == touFirstYes) {
			t.Errorf("%s: پیش از تشخیص مرگ نشان %v", c.name, mk)
		}
		touStat.udp.Store(0)
	}
}

// نقش روی سیم: با همتای دارای بیت 7، با همتای بی بیت join ساده.
func TestTouFirstWireRole(t *testing.T) {
	setHedge3(t, true)
	setZDU(t, true)
	for _, peer := range []bool{false, true} {
		lm, ls := zduPool(2, 0)
		for _, l := range ls {
			pi := *l.mtr.peerInfo.Load()
			if pi.Ext &^= capExtLiteHedge; peer {
				pi.Ext |= capExtLiteHedge | capExtIdleGo
			}
			l.mtr.peerInfo.Store(&pi)
		}
		e := zduNewEdge(lm, 6420)
		if _, _, err := e.open(planeLight, nil); err != nil {
			t.Fatal(err)
		}
		if _, _, err := e.open(planeLight, []any{touFirstMark{}}); err != nil {
			t.Fatal(err)
		}
		n := map[byte]int{}
		h := len(mconnHeader(443, 6420, 0))
		for _, l := range ls {
			for _, st := range l.streams() {
				if b := <-st.first; len(b) >= h {
					n[b[h-1]]++
				}
			}
		}
		want := mconnRoleJoin
		if peer {
			want = mconnRoleHedge
		}
		if n[want] != 1 {
			t.Fatalf("همتا %v: نقش‌ها %v", peer, n)
		}
	}
}

// زیرلینک تازه پیش از OPEN می‌رسد (نمونهٔ tw مرحلهٔ ۶). بی کلید: رد و reset. با کلید: پاسخ می‌آید و OPEN
// دیررس، هنگام زنده بودن اتصال یا پس از پایان آن، نه مقصد دوم می‌سازد نه دادهٔ دوباره.
func TestTouFirstJoinBeforeOpen(t *testing.T) {
	for _, on := range []bool{false, true} {
		for _, late := range []string{"alive", "ended"} {
			t.Run(fmt.Sprint(on, "/", late), func(t *testing.T) { touFirstE2E(t, on, late) })
		}
	}
}

func touFirstE2E(t *testing.T, on bool, late string) {
	l606Keys(t, true)
	setHedge3(t, true)
	setLite(t, true)
	resetLiteBudget()
	liteHedge = false                                                                // بودجه پر: اتصال hedge ندارد
	for _, k := range []*atomic.Bool{&mconnSubResend, &stripeResend, &keepStallOn} { // مانند تولید
		o := k.Load()
		t.Cleanup(func() { k.Store(o) })
		k.Store(true)
	}
	l641Set(t, false, true, true)
	touFirstSet(t, on)
	oj := mconnJoinWait
	t.Cleanup(func() { mconnJoinWait = oj })
	mconnJoinWait = 100 * time.Millisecond
	cs, tbl, got := l577Exit(t)
	id := uint64(6421)
	var mu sync.Mutex
	open := mconnHeader(0, id, mconnRoleFirst)
	var n atomic.Int32
	m, err := newMConnIran(id, func(p mPlane, avoid []any) (mSub, any, error) {
		k := int(n.Add(1))
		if k == 1 {
			r, w := io.Pipe()
			return l641Tap{l606Hole{r, w}, &mu, &open}, k, nil
		}
		role := mconnRoleJoin
		if _, mk := takeTouFirstMark(avoid); mk {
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
	t.Cleanup(m.abort)
	m.Write([]byte("request"))
	mWaitFor(t, "نوشتن روی زیرلینک نخست", 2*time.Second, func() bool { mu.Lock(); defer mu.Unlock(); return len(open) > 20 })
	if n.Load() == 1 {
		m.l498OpenLight(nil)
	}
	if !on {
		mWaitFor(t, "reset بی کلید", 3*time.Second, func() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.ended })
		if got.Load() != 0 {
			t.Fatal("مقصد بی OPEN دیده شد")
		}
		return
	}
	mWaitFor(t, "ساخته شدن اتصال", 2*time.Second, func() bool { return tbl.peek(id) != nil })
	send := func() {
		mu.Lock()
		b := append([]byte(nil), open...)
		mu.Unlock()
		st, err := cs.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		st.Write(b)
		t.Cleanup(func() { st.Close() })
		time.Sleep(50 * time.Millisecond)
	}
	if late == "alive" {
		send()
	}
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
	send()
	time.Sleep(200 * time.Millisecond)
	if got.Load() != 1 {
		t.Fatalf("مقصد %d درخواست دید", got.Load())
	}
}
