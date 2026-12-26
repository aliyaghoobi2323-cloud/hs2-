package engine

import (
	"bytes"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

// l670: آیا l669 اتصالی را که ایران هنوز می‌خواهد زود پایان می‌دهد؟ زمان‌ها در این
// آزمون‌ها ۱ به ۱۰۰ کوچک شده‌اند: مهلت ۱۸۰ ثانیه = 1800 ms، مهلت پیشین ۳۰ ثانیه = 300 ms.
const (
	l670Hold = 1800 * time.Millisecond
	l670Old  = 300 * time.Millisecond
)

// مهلت از دیرترین لحظه‌ای که ایران می‌تواند بپیوندد بلندتر است: دو پنجرهٔ سکوت لینک
// (بیکار یا پرکار)، صف پیوستن و مهلت rr156؛ و از انتظار مرگ ناپاک (l597Hold) هم.
func TestL670HoldCoversIran(t *testing.T) {
	need := 2*max(quietSilent, quietSessTimeout) + l597Spread + rstGrace
	if l669Hold < need || l669Hold <= l597Hold {
		t.Fatalf("hold %v: Iran may join up to %v after the exit lost its last sub (unclean hold %v)", l669Hold, need, l597Hold)
	}
}

// l670Join: زیراتصال تازهٔ ایران؛ هر دو سو داده می‌گذرد. want: بایت‌هایی که خارج پیش از
// پیوستن نوشته بود و باید برسد.
func l670Join(t *testing.T, m *mConn, want []byte) net.Conn {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close() })
	m.attach(newTSub(b), 1)
	a.SetDeadline(time.Now().Add(3 * time.Second))
	for got := 0; got < len(want); {
		h := make([]byte, 1)
		if _, err := io.ReadFull(a, h); err != nil {
			t.Fatalf("after the join: %d of %d bytes: %v (conn %v)", got, len(want), err, m.err)
		}
		if h[0] != mRecData {
			t.Fatalf("record %#x", h[0])
		}
		rest := make([]byte, mDataHdr-1)
		io.ReadFull(a, rest)
		off, n := int(beU64(rest)), int(rest[8])<<8|int(rest[9])
		d := make([]byte, n)
		if _, err := io.ReadFull(a, d); err != nil || off != got || !bytes.Equal(d, want[off:off+n]) {
			t.Fatalf("data at %d (want %d) n=%d err=%v", off, got, n, err)
		}
		got += n
	}
	return a
}

func beU64(b []byte) (v uint64) {
	for _, x := range b[:8] {
		v = v<<8 | uint64(x)
	}
	return
}

// قطع کامل ۳۵ تا ۶۰ ثانیه، ایران خاموش تا آگاه شدن (۹۰ و ۱۶۰ ثانیه): پیوستن دیر.
// مهلت تازه نگه می‌دارد؛ مهلت ۳۰ ثانیه همین اتصال را بسته بود (دلیل تغییر).
func TestL670LateJoin(t *testing.T) {
	for _, s := range []int{35, 60, 90, 160} {
		d := time.Duration(s) * 10 * time.Millisecond
		setL669(t, true, l670Hold)
		m := l669Orphan(t)
		if l669Dead(m, d) {
			t.Fatalf("%d s: ended before the join: %v", s, m.err)
		}
		go m.Write([]byte("reply"))
		l670Join(t, m, []byte("reply"))
	}
	setL669(t, true, l670Old)
	if m := l669Orphan(t); !l669Dead(m, 600*time.Millisecond) {
		t.Fatal("the 30 s hold kept a conn for 60 s: the test shows nothing")
	}
}

// تماس با سکوت بلند: مقصد هنگام بی‌زیراتصالی حرف می‌زند، بایت‌ها پس از پیوستن درست
// می‌رسند؛ سپس سکوتی بلندتر از مهلت روی زیراتصال زنده اتصال را نمی‌بندد.
func TestL670QuietCall(t *testing.T) {
	setL669(t, true, l670Hold/3)
	m := l669Orphan(t)
	say := randBytes(4000, 670)
	go m.Write(say)
	if l669Dead(m, 400*time.Millisecond) {
		t.Fatalf("ended while silent: %v", m.err)
	}
	l670Join(t, m, say)
	m.mu.Lock()
	armed := m.l669T != nil
	m.mu.Unlock()
	if armed || l669Dead(m, l670Hold/3+300*time.Millisecond) {
		t.Fatalf("silence on a live sub: armed %v err %v", armed, m.err)
	}
}

// کاربر نیمه‌بسته (FIN خوانده شد) و دانلود بلند: پیوستن در مهلت باقی را می‌رساند؛ بی
// پیوستن پایان errMConnPeerDone است و نویسنده خطا می‌بیند.
func TestL670HalfClosedDownload(t *testing.T) {
	for _, join := range []bool{true, false} {
		setL669(t, true, l670Hold/3)
		m := l669Orphan(t)
		m.recvFin(0)
		body := randBytes(200000, 671)
		werr := make(chan error, 1)
		go func() { _, err := m.Write(body); werr <- err }()
		if join {
			if l669Dead(m, 400*time.Millisecond) {
				t.Fatalf("ended: %v", m.err)
			}
			l670Join(t, m, body)
			if err := <-werr; err != nil {
				t.Fatal(err)
			}
			continue
		}
		if !l669Dead(m, 2*time.Second) || !errors.Is(m.err, errMConnPeerDone) {
			t.Fatalf("no join: err %v", m.err)
		}
	}
}

// ZDU ایران: پروسهٔ پیر خبر پایان می‌دهد (rr157): بی‌درنگ، و زمان‌سنج نمی‌ماند. پروسهٔ
// پیر بی‌خبر می‌رود: پس از مهلت پایان. ZDU خارج: اتصال در پروسهٔ پیر می‌ماند و ایران
// روی لینک‌های همان پروسه می‌پیوندد (TestL670LateJoin).
func TestL670IranProcessGone(t *testing.T) {
	setL669(t, true, l670Hold/3)
	m, n := l669Orphan(t), l669Stat.ended.Load()
	m.rstPeerEnded()
	if !l669Dead(m, 200*time.Millisecond) || m.l669T != nil {
		t.Fatalf("end notice: err %v timer %v", m.err, m.l669T)
	}
	time.Sleep(l670Hold/3 + 100*time.Millisecond)
	if l669Stat.ended.Load() != n {
		t.Fatal("counted a conn that had ended")
	}
	if m = l669Orphan(t); !l669Dead(m, 2*time.Second) || !errors.Is(m.err, errMConnSubsDied) {
		t.Fatalf("silent exit of Iran's process: %v", m.err)
	}
}

// جفت کامل؛ ایران همان کد p26 است (کلید تنها در خارج): زیراتصال دوم با دست‌دادن بسته
// می‌شود در حالی که لینک نخست تنها در خارج مرده است. ایران دیر آگاه می‌شود، می‌پیوندد
// و هر دو سو بایت به بایت درست ادامه می‌دهد.
func TestL670OldIranPair(t *testing.T) {
	rstBigRing(t)
	setRst(t, true, true)
	setCloseHS(t, true)
	for _, on := range []bool{false, true} {
		setL669(t, on, l670Hold)
		n, iran, exit := newRstPair(t)
		armed := l669Stat.armed.Load()
		iran.mu.Lock()
		p := iran.primary.Load()
		var c *msub
		for _, s := range iran.subs {
			if s != p {
				c = s
			}
		}
		iran.mu.Unlock()
		pl := n.link(p.key.(int))
		pl.iran.drop.Store(true)
		// ترتیب بذر 2000003: خارج مرگ p را می‌بیند (ایران نه)، سپس CLOSE-REQ، ACK، DONE
		var ep *msub
		exit.mu.Lock()
		for _, s := range exit.subs {
			if s.rw == mSub(pl.exit) {
				ep = s
			}
		}
		exit.mu.Unlock()
		exit.subGone(ep, io.ErrUnexpectedEOF)
		iran.mu.Lock()
		iran.closeReqLocked(c)
		iran.mu.Unlock()
		iran.kickMgr()
		mWaitFor(t, "exit without a sub: "+rstDumpSubs(exit)+" | "+rstDumpSubs(iran), 3*time.Second, func() bool { return l538Subs(exit) == 0 })
		exit.mu.Lock()
		held := exit.rstHold
		exit.mu.Unlock()
		if n := l669Stat.armed.Load() - armed; held || on != (n == 1) {
			t.Fatalf("on=%v: armed %d, rstHold %v: not the clean-close case", on, n, held)
		}
		time.Sleep(600 * time.Millisecond) // ایران ۶۰ ثانیه بی‌خبر
		if rstEnded(exit) {
			t.Fatalf("on=%v: exit ended before Iran knew: %v", on, exit.err)
		}
		pl.exit.Close()
		pl.iran.Close()
		req, resp := randBytes(20000, 672), randBytes(30000, 673)
		both(t,
			func() error { return xfer(iran, req, 2000, 0) }, func() error { return readN(exit, req) },
			func() error { return xfer(exit, resp, 2000, 0) }, func() error { return readN(iran, resp) })
		noExtra(t, iran, exit)
		closeAndWait(t, iran, exit)
	}
}
