package engine

import (
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/xtaci/smux"
)

func l606Keys(t *testing.T, on bool) {
	l577Keys(t, true)
	a, b, k := l606Late.Load(), l606HedgeFin.Load(), l627Rec.Load()
	t.Cleanup(func() { l606Late.Store(a); l606HedgeFin.Store(b); l627Rec.Store(k) })
	l627Rec.Store(false) // با l627 زیراتصال دیررس پاسخ می‌گیرد، نه بستن بی‌صدا
	l606Late.Store(on)
	l606HedgeFin.Store(on)
}

// l606Raw: زیراتصالی تنها با سرآیند؛ آنچه خارج پیش از EOF بفرستد برمی‌گرداند.
func l606Raw(t *testing.T, cs *smux.Session, id uint64, role byte, end bool) []byte {
	st, err := cs.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Write(mconnHeader(0, id, role)); err != nil {
		t.Fatal(err)
	}
	if end {
		return nil
	}
	st.SetReadDeadline(time.Now().Add(5 * time.Second))
	b, err := io.ReadAll(st)
	if err != nil {
		t.Fatalf("late sub: %v", err)
	}
	return b
}

func l606Empty(t *testing.T, tbl *mconnTable) {
	t.Helper()
	mWaitFor(t, "table empty", 10*time.Second, func() bool { return tbl.size() == 0 })
}

// عیب ۱ (۱۲۱ از ۱۴۶ مورد آزمایشگاه): hedge تنها با سرآیند آمد و بسته شد، اتصالش
// بی بایت مرد، و first که درخواست را داشت RST گرفت.
func TestL606BareHedgeThenFirst(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprint(on), func(t *testing.T) { l606BareHedge(t, on) }) // هر کلید با پاک‌سازی خودش
	}
}

func l606BareHedge(t *testing.T, on bool) {
	l606Keys(t, on)
	cs, tbl, got := l577Exit(t)
	l606Raw(t, cs, 6060, mconnRoleHedge, true)
	mWaitFor(t, "tombstone", 10*time.Second, func() bool { return tbl.tombed(6060) })
	s, err := l577Ask(cs, 6060, mconnRoleFirst)
	if on && (s != "re:request" || err != nil || got.Load() != 1) {
		t.Fatalf("on: %q %v, %d requests", s, err, got.Load())
	}
	if !on && !errors.Is(err, errMConnReset) {
		t.Fatalf("off: %q %v, want the reset", s, err)
	}
}

// همان عیب، ولی first میان مرگ و حذف اتصال می‌رسد.
func TestL606FirstMeetsDeadConn(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprint(on), func(t *testing.T) { l606MeetsDead(t, on) }) // هر کلید با پاک‌سازی خودش
	}
}

func l606MeetsDead(t *testing.T, on bool) {
	l606Keys(t, on)
	cs, tbl, got := l577Exit(t)
	mc := newMConnExit(6061)
	if !tbl.create(6061, mc) {
		t.Fatal("create")
	}
	mc.end(errMConnSubsDied, false)
	time.AfterFunc(100*time.Millisecond, func() { tbl.remove(6061, mc) })
	s, err := l577Ask(cs, 6061, mconnRoleFirst)
	if ok := s == "re:request" && err == nil && got.Load() == 1; ok != on {
		t.Fatalf("key %v: %q %v, %d requests", on, s, err, got.Load())
	}
}

// عیب ۲ (۲۴ از ۱۴۶): پاسخ داده شد و اتصال تمیز بسته شد؛ زیراتصال دیررس نباید RST
// بگیرد (از پاسخ جلو می‌زند) و درخواست هم نباید تکرار شود.
func TestL606LateSubNoRst(t *testing.T) {
	oj := mconnJoinWait
	t.Cleanup(func() { mconnJoinWait = oj })
	mconnJoinWait = 50 * time.Millisecond
	for _, on := range []bool{false, true} {
		l606Keys(t, on)
		cs, tbl, got := l577Exit(t)
		if s, err := l577Ask(cs, 6062, mconnRoleFirst); s != "re:request" || err != nil {
			t.Fatal(s, err)
		}
		l606Empty(t, tbl)
		for _, role := range []byte{mconnRoleHedge, mconnRoleFirst, mconnRoleJoin} {
			b := l606Raw(t, cs, 6062, role, false)
			if on && len(b) != 0 || !on && (len(b) != 1 || b[0] != mRecRst) {
				t.Errorf("key %v role %d: read %v", on, role, b)
			}
		}
		if on { // پیوند پاسخ تاریک مانده: پس از مهلت، RST
			oq := l606QuietFor
			l606QuietFor = -mconnJoinWait
			for _, role := range []byte{mconnRoleHedge, mconnRoleFirst, mconnRoleJoin} {
				if b := l606Raw(t, cs, 6062, role, false); len(b) != 1 || b[0] != mRecRst {
					t.Errorf("after the window, role %d: read %v", role, b)
				}
			}
			l606QuietFor = oq
		}
		// بی زیراتصال زنده، ایران با role 5 می‌پرسد و باید RST بگیرد
		if b := l606Raw(t, cs, 6062, mconnRoleRstJoin, false); rescueRstOn.Load() && (len(b) != 1 || b[0] != mRecRst) {
			t.Errorf("key %v role 5: read %v", on, b)
		}
		if got.Load() != 1 {
			t.Errorf("key %v: %d requests", on, got.Load())
		}
	}
}

// RST راستین: اتصالی که با abort یا مرگ زیراتصال‌ها پس از داده پایان یافت همچنان RST می‌دهد.
func TestL606RealResetStays(t *testing.T) {
	l606Keys(t, true)
	for i, e := range []error{errMConnAborted, errMConnSubsDied, errMConnPeerDone} {
		tbl := newMConnTable()
		id := uint64(6063 + i)
		mc := newMConnExit(id)
		tbl.create(id, mc)
		mc.mu.Lock()
		mc.sendOff, mc.wclosed = 10, true
		mc.mu.Unlock()
		mc.end(e, e == errMConnAborted)
		tbl.remove(id, mc)
		for _, role := range []byte{mconnRoleFirst, mconnRoleHedge} {
			f := &l502FakeSt{}
			if !l502TombRefuse(tbl, id, role, f) || len(f.w) != 1 || f.w[0] != mRecRst || !f.closed {
				t.Errorf("%v role %d: %v", e, role, f.w)
			}
		}
		if tbl.l606Missed(id) {
			t.Errorf("%v: join not reset", e)
		}
	}
}

// l606Hole: زیراتصال first روی پیوندی که چیزی نمی‌رساند.
type l606Hole struct {
	r *io.PipeReader
	w *io.PipeWriter
}

func (h l606Hole) Read(p []byte) (int, error)  { return h.r.Read(p) }
func (h l606Hole) Write(p []byte) (int, error) { return len(p), nil }
func (h l606Hole) Close() error                { return h.w.Close() }

// ایران: کاربر پیش از باز شدن hedge نیمه می‌بندد و پیوند first تاریک است. با کلید
// درخواست و FIN روی hedge می‌روند و پاسخ می‌آید.
func TestL606HedgeAfterHalfClose(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprint(on), func(t *testing.T) { l606HedgeHC(t, on) }) // هر کلید با پاک‌سازی خودش
	}
}

func l606HedgeHC(t *testing.T, on bool) {
	l606Keys(t, on)
	setHedge3(t, true)
	setLite(t, true)
	resetLiteBudget()
	cs, _, got := l577Exit(t)
	first, hold := true, make(chan struct{})
	m, err := newMConnIran(6070, func(p mPlane, avoid []any) (mSub, any, error) {
		if first {
			first = false
			r, w := io.Pipe()
			return l606Hole{r, w}, 1, nil
		}
		_, hedge := takeHedgeMark(avoid)
		if !hedge {
			return nil, nil, errMConnNoLink
		}
		<-hold
		st, err := cs.OpenStream()
		if err != nil {
			return nil, nil, err
		}
		st.Write(mconnHeader(0, 6070, mconnRoleHedge))
		return &mconnSub{stream: st, release: func() {}}, 2, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	m.Write([]byte("request"))
	m.CloseWrite()
	close(hold)
	res := make(chan string, 1)
	go func() { b, _ := io.ReadAll(m); res <- string(b) }()
	s := ""
	select {
	case s = <-res:
	case <-time.After(700 * time.Millisecond):
	}
	m.abort()
	if ok := s == "re:request" && got.Load() == 1; ok != on {
		t.Fatalf("key %v: %q, %d requests", on, s, got.Load())
	}
}

// همان عیب ۱ با نگه‌داشتن rr156/l597: اتصال بی‌بایت hedge نگه داشته می‌شود و first به آن
// می‌پیوندد. بی کلید خارج RRST(0,0) می‌پرسد؛ ایران اگر حلقهٔ کامل ندارد اتصال را می‌کُشد (آزمایشگاه K1، ۱۲۴ مورد).
func TestL606FirstMeetsHeldConn(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprint(on), func(t *testing.T) { l606Held(t, on) })
	}
}

func l606Held(t *testing.T, on bool) {
	l606Keys(t, on)
	setRst(t, true, true)
	setRescue(t, true)
	oh, or := l597Dead.Load(), rescueRecOn.Load()
	t.Cleanup(func() { l597Dead.Store(oh); rescueRecOn.Store(or) })
	l597Dead.Store(true)
	rescueRecOn.Store(true)
	setLite(t, true)
	cs, tbl, got := l577Exit(t)
	st, err := cs.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	st.Write(mconnHeader(0, 6080, mconnRoleHedge))
	mWaitFor(t, "conn", 5*time.Second, func() bool { return tbl.peek(6080) != nil })
	mc := tbl.peek(6080)
	mc.mu.Lock()
	mc.rscCap = true // خارج طرف را نجات‌پذیر می‌شناسد
	mc.mu.Unlock()
	mc.rkMu.Lock()
	mc.rk.on = true
	mc.rkMu.Unlock()
	st.Close()
	mWaitFor(t, "held", 5*time.Second, func() bool { mc.mu.Lock(); defer mc.mu.Unlock(); return mc.rstHold })
	ask := l597Stat.joinAsk.Load()
	s, err := l577Ask(cs, 6080, mconnRoleFirst)
	asked := l597Stat.joinAsk.Load() - ask
	if on && (s != "re:request" || err != nil || got.Load() != 1 || asked != 0) || !on && asked != 1 {
		t.Fatalf("key %v: %q %v, %d requests, asked %d", on, s, err, got.Load(), asked)
	}
}
