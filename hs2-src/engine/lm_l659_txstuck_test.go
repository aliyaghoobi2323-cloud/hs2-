package engine

import (
	"context"
	"math/rand"
	"testing"
	"time"
)

// l659: بازبینی HS2_L655_TXSTUCK.

func l659Pool(n int) (*LinkManager, []*l576Link) {
	ls := make([]*l576Link, n)
	for i := range ls {
		ls[i] = newL576Link("10.0.0." + string(rune('1'+i%8)))
	}
	lm := mcManager()
	lm.exitInfo.Store(ls[0].mtr.peerInfo.Load())
	for i, l := range ls {
		lm.links = append(lm.links, &managedLink{link: l, id: i, mtr: l.mtr})
	}
	return lm, ls
}

// همهٔ لینک‌ها یخ‌زده (شنوا یا خاموش): هیچ گشایشی بی‌لینک نمی‌ماند، نخستین و پیوستن هر دو.
func TestL659AllStuck(t *testing.T) {
	setL576(t, true)
	setLite(t, true)
	for _, heard := range []bool{true, false} {
		setL655(t, true)
		lm, ls := l659Pool(16)
		for _, l := range ls {
			l.mtr.l655Tx.Store(true)
			if heard {
				l576Hear(t, l.mtr)
			} else {
				l576Silence(l.mtr, 3*time.Second)
			}
		}
		for i := 0; i < 20; i++ {
			e := &mconnEdge{ctx: context.Background(), lm: lm, port: 2090, id: uint64(659 + i)}
			for k := 0; k < 2; k++ { // نخستین، سپس پیوستن
				var r l576Res
				select {
				case r = <-l576Go(e, nil):
				case <-time.After(2 * time.Second):
					t.Fatalf("شنوا %v: گشایش %d ماند", heard, k)
				}
				if r.err != nil {
					t.Fatalf("شنوا %v: گشایش %d بی‌لینک: %v", heard, k, r.err)
				}
				defer r.s.Close()
			}
		}
	}
}

// بازگشت مسیر پهن: ۱۴۰ لینک از ۱۶۰ هم‌زمان یخ می‌زنند و می‌شنوند؛ در هر پنجره بیش از یک شانزدهم جایگزین
// نمی‌شود، حتی اگر جایگزین‌شده‌ها زود پاک شوند، و هیچ لینکی draining نمی‌شود.
func TestL659ReplaceStorm(t *testing.T) {
	lm, ls := l659Pool(160)
	st := map[Link]tcpStat{}
	for i, l := range ls {
		st[l] = tcpStat{unacked: 9, rtoUs: 22e6, bytesAcked: 5}
		if i >= 140 {
			st[l] = tcpStat{rtoUs: 3e5}
		}
	}
	read := func(l Link) (tcpStat, bool) { return st[l], true }
	sts := map[*managedLink]*l655St{}
	r0, now := l655Stat.replaced.Load(), ctrlNow()
	for i := 0; i < 5*22; i++ { // ۲۲ ثانیه
		now += int64(l655Tick)
		for _, l := range ls {
			l.mtr.lastRd.Store(now)
		}
		lm.l655Pass(sts, now, read)
		for _, ml := range lm.links { // جایگزین‌شده بی‌درنگ باز می‌گردد
			if ml.draining {
				t.Fatal("draining")
			}
			if ml.degraded {
				st[ml.link] = tcpStat{}
			}
		}
	}
	if n := l655Stat.replaced.Load() - r0; n < 10 || n > 30 {
		t.Fatalf("جایگزین در ۲۲ ثانیه: %d (سقف ۱۰ در هر ۱۰ ثانیه)", n)
	}
	for _, ml := range lm.links {
		l655Set(ml, sts[ml], false)
	}
}

// رها کردن گشایش هم‌زمان با رسیدن SYN: مقصد دقیقا یک سرآیند می‌بیند، هرگز دو یا صفر.
func TestL659SynOnce(t *testing.T) {
	setL576(t, false)
	setLite(t, true)
	setL655(t, true)
	moved := 0
	for i := 0; i < 60; i++ {
		l576Sec.Store(0)
		dark, live := newL576Link("10.0.0.1"), newL576Link("10.0.0.2")
		dark.syn, dark.gate = true, make(chan struct{})
		dark.mtr.lastRd.Store(ctrlNow())
		live.mtr.lastRd.Store(ctrlNow())
		lm, add := l576Pool(dark, live)
		e := &mconnEdge{ctx: context.Background(), lm: lm, port: 2090, id: uint64(i)}
		t0 := time.Now()
		ch := l576Go(e, nil)
		mWaitFor(t, "گشایش", time.Second, func() bool { return dark.opens.Load() == 1 })
		add()
		dark.mtr.l655Tx.Store(true)
		time.AfterFunc(l576First+time.Duration(i%20-10)*150*time.Microsecond-time.Since(t0), func() { close(dark.gate) })
		r := <-ch
		if r.err != nil {
			t.Fatal(r.err)
		}
		mWaitFor(t, "سرآیند", time.Second, func() bool { return dark.headers.Load()+live.headers.Load() == 1 })
		time.Sleep(3 * time.Millisecond)
		if d, l := dark.headers.Load(), live.headers.Load(); d+l != 1 {
			t.Fatalf("دور %d: سرآیند %d و %d", i, d, l)
		}
		moved += int(live.headers.Load())
		r.s.Close()
	}
	t.Logf("جابه‌جا %d از 60", moved)
}

// لینک سالم کم‌کار با اتلاف (هر بسته ۴٪، RTO از ۳۰۰ ms دوبرابرشونده، بی بازفرستی تند): نشان نادرست کمیاب است
// و لینک بیکار هرگز نشان نمی‌خورد، هر چه RTO باشد.
func TestL659LossFalseMark(t *testing.T) {
	rng := rand.New(rand.NewSource(659))
	for _, c := range []struct {
		loss float64
		max  int // در ۱۶۰ لینک، ۵ دقیقه، هر ثانیه یک بسته: ۴۸۰۰۰ بسته
	}{{0, 0}, {0.04, 12}} {
		marks := 0
		for l := 0; l < 160; l++ {
			var s l655St
			acked, now, was := uint64(1), int64(1), false
			for pk := 0; pk < 300; pk++ {
				at, rto, back := now+int64(rng.Intn(900))*1e6, 300*time.Millisecond, 0
				done := at + 80e6
				for rng.Float64() < c.loss*2-c.loss*c.loss { // داده یا تأیید
					done += int64(rto)
					rto *= 2
					back++
				}
				end := max(now+1e9, done)
				for ; now < end; now += int64(l655Tick) {
					x := tcpStat{bytesAcked: acked, rtoUs: 300_000, minRttUs: 80_000}
					if now >= at && now < done {
						x.unacked = 1
						for k, z := at+3e8, int64(3e8); k <= now; k += z { // RTO کنونی پس از هر باخت
							z *= 2
							x.rtoUs = uint32(z / 1000)
						}
					} else if now >= done {
						x.bytesAcked = acked + 1
					}
					on := s.step(x, now)
					if on && !was {
						marks++
					}
					was = on
				}
				acked++
			}
		}
		if marks > c.max {
			t.Fatalf("اتلاف %v: %d نشان نادرست", c.loss, marks)
		}
		t.Logf("اتلاف %v: %d نشان در 48000 بسته", c.loss, marks)
	}
	var s l655St
	for now := int64(1); now < 600e9; now += int64(l655Tick) {
		if s.step(tcpStat{rtoUs: 120e6, bytesAcked: 7}, now) {
			t.Fatal("لینک بیکار نشان خورد")
		}
	}
}

// هزینهٔ یک نوبت حلقه با ۱۶۰ لینک، بی خواندن سوکت (سوکت: BenchmarkL659TCPInfo).
func BenchmarkL659Pass(b *testing.B) {
	lm, _ := l659Pool(160)
	sts := map[*managedLink]*l655St{}
	now := ctrlNow()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		now += int64(l655Tick)
		lm.l655Pass(sts, now, func(Link) (tcpStat, bool) { return tcpStat{bytesAcked: uint64(i)}, true })
	}
}
