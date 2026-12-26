package engine

import (
	"bytes"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"
)

func setL664(t *testing.T, on bool, q *atomic.Int64) {
	old, f := l664On.Load(), l664Outq
	l664On.Store(on)
	l664Outq = func(*msub) (uint64, bool) { return uint64(max(0, q.Load())), q.Load() >= 0 }
	t.Cleanup(func() { l664On.Store(old); l664Outq = f })
}

// l664Early: اتصال l650Conn که خارج پیش‌تر ۵۰۰ بایت روی اصلی a فرستاده، دو ثانیه پیش از واپسین خواندن لینک a:
// حدس زمانی l650 آن را «رسیده» می‌داند. سپس لینک ۱۰۰۰ بایت دیگر هم نوشته است.
func l664Early(t *testing.T) (m *mConn, a, b *msub) {
	m, a, b = l650Conn()
	rd, rc := a.dcMtr.lastRd.Load(), a.lastRecv.Load()
	a.dcMtr.lastRd.Store(ctrlNow())
	a.lastRecv.Store(monoNano(time.Now()))
	l661Only(t, "early bytes", l661Send(t, m, 500), 0)
	a.dcMtr.wrBytes.Add(520)
	m.mu.Lock()
	a.l664NoteLocked()
	m.mu.Unlock()
	a.dcMtr.wrBytes.Add(1000)
	a.lastPush = time.Now().Add(-5 * time.Second) // لینک ۳ ثانیه پیش خوانده: ۲ ثانیه فاصله، بیش از l650Rtt
	a.dcMtr.lastRd.Store(rd)
	a.lastRecv.Store(rc)
	return
}

// حدس نادرست: بایت‌های پیشین هنوز در صف سوکت‌اند. l650 تنها جابه‌جا می‌کند (سوراخ)، با سند ACK نه؛ با سند رسیدن آری؛ سند نامعلوم نه.
func TestL664WrongGuess(t *testing.T) {
	setHedge3(t, true)
	setL650(t, true)
	for _, c := range []struct {
		what string
		on   bool
		q    int64
		want int
	}{
		{"l650 alone, bytes unacked: moves over a hole", false, 1520, 1},
		{"ack proof, bytes unacked", true, 1520, 0},
		{"ack proof, one byte unacked", true, 1001, 0},
		{"ack proof, only later bytes unacked", true, 1000, 1},
		{"ack proof, socket unknown", true, -1, 0},
	} {
		var q atomic.Int64
		q.Store(c.q)
		setL664(t, c.on, &q)
		l664On.Store(true) // نشان نوشتن در هر دو حالت
		m, _, _ := l664Early(t)
		l664On.Store(c.on)
		g := l664Stat.guess.Load()
		l661Only(t, c.what, l661Send(t, m, 32), c.want)
		if refused := l664Stat.guess.Load() - g; refused != uint64(map[bool]int{true: 1}[c.on && c.want == 0]) {
			t.Fatalf("%s: guess-refused %d", c.what, refused)
		}
	}
}

// بی نشان (کلید میانهٔ اتصال روشن شده یا نوشتن هنوز پایان نیافته): جابه‌جا نکن. بی بایت پیشین: سند لازم نیست.
func TestL664NoMark(t *testing.T) {
	setHedge3(t, true)
	setL650(t, true)
	var q atomic.Int64
	setL664(t, true, &q)
	m, a, _ := l664Early(t)
	a.l664Set = false
	l661Only(t, "no mark", l661Send(t, m, 32), 0)
	m, a, b := l650Conn()
	q.Store(-1)
	if onA, onB := l650Reply(t, m, a, b); onA || !onB {
		t.Fatalf("first bytes: on dark %v, on live %v", onA, onB)
	}
}

// l664Rx: گیرندهٔ ایران پس از حدس نادرست: [0,500) در راه گم، [500,532) و FIN از زیراتصال زنده رسیده.
func l664Rx(t *testing.T) (m *mConn, s *msub, all []byte, put func(lo, hi int)) {
	m = &mConn{iran: true, lite: true, mode: planeLight, kick: make(chan struct{}, 1)}
	m.sendCond.L = &m.mu
	m.r.cond.L = &m.r.mu
	s = &msub{m: m, idx: 1, kick: make(chan struct{}, 1)}
	all = randBytes(532, 664)
	put = func(lo, hi int) {
		c := getChunkN(mRecData, mDataHdr+hi-lo)
		c.n = hi - lo
		copy(c.buf[:], all[lo:hi]) // مانند readLoop: بار بی سرآیند
		m.deliver(s, uint64(lo), c, hi-lo)
	}
	put(500, 532)
	m.recvFin(532)
	return
}

func l664ReadAll(m *mConn) chan struct {
	b   []byte
	err error
} {
	ch := make(chan struct {
		b   []byte
		err error
	}, 1)
	go func() {
		b, err := io.ReadAll(readerFunc(m.Read))
		ch <- struct {
			b   []byte
			err error
		}{b, err}
	}()
	return ch
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// سوراخ: کاربر نه بایت نادرست می‌گیرد نه پایان زودرس؛ با رسیدن بایت‌ها (بازگشت مسیر) پاسخ درست و یک بار، حتی با رسیدن دوبارهٔ همان.
func TestL664HoleFilled(t *testing.T) {
	m, _, all, put := l664Rx(t)
	ch := l664ReadAll(m)
	select {
	case r := <-ch:
		t.Fatalf("read past the hole: %d bytes err %v", len(r.b), r.err)
	case <-time.After(100 * time.Millisecond):
	}
	put(500, 532) // رونوشت پیش از پر شدن
	put(0, 500)
	put(0, 500)
	put(500, 532) // رونوشت پس از پر شدن
	if r := <-ch; r.err != nil || !bytes.Equal(r.b, all) {
		t.Fatalf("got %d bytes err %v", len(r.b), r.err)
	}
}

// سوراخی که پر نمی‌شود: پس از mGapTimeout ایستاده شمرده می‌شود و کاربر خطا می‌گیرد، نه پاسخ کوتاه با پایان پاک.
func TestL664HoleTimeout(t *testing.T) {
	m, _, _, _ := l664Rx(t)
	ch := l664ReadAll(m)
	now := time.Now()
	if st, pend := m.gapCheck(now); st || !pend {
		t.Fatalf("at once: stalled %v pending %v", st, pend)
	}
	if st, _ := m.gapCheck(now.Add(mGapTimeout - time.Second)); st {
		t.Fatal("stalled too early")
	}
	if st, _ := m.gapCheck(now.Add(mGapTimeout + time.Second)); !st {
		t.Fatal("not stalled after mGapTimeout")
	}
	m.r.mu.Lock() // همان که end(errMConnGap) برای خواننده می‌کند
	m.r.err = errMConnGap
	m.r.cond.Broadcast()
	m.r.mu.Unlock()
	if r := <-ch; len(r.b) != 0 || !errors.Is(r.err, errMConnGap) {
		t.Fatalf("got %d bytes err %v, want 0 and the gap error", len(r.b), r.err)
	}
}
