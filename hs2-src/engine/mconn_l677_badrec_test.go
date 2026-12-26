package engine

import (
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"testing"
	"time"
)

func setL677(t *testing.T, on bool) { t.Helper(); setKey145(t, &l677On, on) }

// l677Start: نجات records آغاز شده، پاسخ پیوستن نخست answer دیر می‌آید، پیوستن نخست خاموش شمرده شده و گشایش کوشش
// دوم open طول می‌کشد (fail: و ناکام می‌شود).
func l677Start(t *testing.T, answer, open time.Duration, fail bool) (n *tNet, iran, exit *mConn, first *msub, req, mid, resp []byte) {
	t.Helper()
	setKey145(t, &rescueRetryOn, true)
	n, iran, exit = newRRPair(t)
	jh := &joinHooks{fs: []func(*tLink){
		func(l *tLink) { l.exit.stall(answer) },
		func(l *tLink) { time.Sleep(open) },
	}}
	n.hook = jh.hook
	set := rrLiveKeys(iran)
	blackhole(n, set)
	req, resp, mid = randBytes(7000, 15), randBytes(9000, 16), randBytes(6000, 17)
	if _, err := iran.Write(req); err != nil {
		t.Fatal(err)
	}
	if _, err := exit.Write(resp); err != nil {
		t.Fatal(err)
	}
	jh.arm.Store(true)
	rrNow(t, iran, set)
	if _, err := iran.Write(mid); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	n.fail.Store(fail)
	iran.mu.Lock()
	first = iran.rrSub
	iran.rescueRetrySilentLocked(map[any]bool{first.key: true})
	iran.mu.Unlock()
	return
}

func l677Ended(m *mConn) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return fmt.Sprint(m.err), m.ended
}

// بازتولید l670: پاسخ پیوستن نخست هنگام باز شدن کوشش دوم؛ در پروسهٔ در حال تخلیه هم.
func TestL677AnswerWhileRetryOpens(t *testing.T) {
	for _, drain := range []bool{false, true} {
		t.Run(fmt.Sprintf("drain=%v", drain), func(t *testing.T) {
			setL677(t, true)
			setKey145(t, &zduDraining, drain)
			tk, bad := l677Stat.taken.Load(), l677Stat.bad.Load()
			_, iran, exit, _, req, mid, resp := l677Start(t, 150*time.Millisecond, 500*time.Millisecond, false)
			mWaitFor(t, "taken", time.Second, func() bool { return l677Stat.taken.Load() > tk })
			rs169Finish(t, iran, exit, req, mid, resp)
			if l677Stat.bad.Load() != bad {
				t.Fatal("counted bad")
			}
		})
	}
}

// کلید خاموش: همان شکست پیشین.
func TestL677KeyOff(t *testing.T) {
	setL677(t, false)
	_, iran, exit, _, _, _, _ := l677Start(t, 100*time.Millisecond, 400*time.Millisecond, false)
	mWaitFor(t, "bad record", 2*time.Second, func() bool { e, end := l677Ended(iran); return end && strings.Contains(e, "bad record") })
	exit.Close()
}

// کوشش دوم باز نمی‌شود: پاسخ (پس از ناکامی) پیوستن نخست را به خدمت برمی‌گرداند؛ هیچ بایتی گم نمی‌شود.
func TestL677AnswerAfterRetryFailed(t *testing.T) {
	setL677(t, true)
	st := l677Stat.settled.Load()
	_, iran, exit, first, req, mid, resp := l677Start(t, 200*time.Millisecond, 0, true)
	mWaitFor(t, "settled", 2*time.Second, func() bool { return l677Stat.settled.Load() > st })
	iran.mu.Lock()
	aband, phase := first.rrAband, iran.rrPhase
	iran.mu.Unlock()
	if aband || phase != 2 {
		t.Fatalf("rrAband %v phase %d", aband, phase)
	}
	rs169Finish(t, iran, exit, req, mid, resp)
}

// داوری رکورد: نپرسیده، بازهٔ ناممکن و پاسخ دوم ناهمسان نادرست‌اند؛ تکرار همان پاسخ نه.
func TestL677RealBadRecordStillBad(t *testing.T) {
	setL677(t, true)
	setKey145(t, &rescueRetryOn, true)
	n, iran, exit := newRRPair(t)
	live := iran.primary.Load()
	if iran.onRRescueAns(live, false, 0, 0) {
		t.Fatal("an answer on a sub that never asked was taken")
	}
	set := rrLiveKeys(iran)
	blackhole(n, set)
	req := randBytes(7000, 15)
	if _, err := iran.Write(req); err != nil {
		t.Fatal(err)
	}
	rrNow(t, iran, set)
	mWaitFor(t, "answered", 2*time.Second, func() bool { iran.mu.Lock(); defer iran.mu.Unlock(); return iran.rrPhase == 2 })
	iran.mu.Lock()
	s, a, off := iran.rrSub, iran.rrSub.l677, iran.sendOff
	iran.mu.Unlock()
	if !iran.onRRescueAns(s, a.nak, a.bk, a.rk) {
		t.Fatal("the same answer again was a bad record")
	}
	if iran.onRRescueAns(s, a.nak, a.bk+1, a.rk) || iran.onRRescueAns(s, !a.nak, a.bk, a.rk) {
		t.Fatal("a different second answer was taken")
	}
	for _, c := range []l677Sub{{asked: true, bk: a.ri, rk: off + 1, ri: a.ri}, {asked: true, bk: 4, rk: 0, ri: 5}} {
		iran.mu.Lock()
		s.l677 = l677Sub{asked: true, ri: c.ri}
		iran.mu.Unlock()
		if iran.onRRescueAns(s, false, c.bk, c.rk) {
			t.Fatalf("impossible range (%d,%d) taken", c.bk, c.rk)
		}
	}
	if err := readN(exit, req); err != nil {
		t.Fatal(err)
	}
	closeAndWait(t, iran, exit)
}

// حلقه [rk, Bi) را ندارد: با کوشش دوم در راه تصمیم با آن است؛ بی آن اتصال با خطای خودش پایان می‌گیرد، نه با سوراخ بی‌پایان.
func TestL677ShortAnswer(t *testing.T) {
	setL677(t, true)
	m := &mConn{iran: true, rrRetried: true, l677Open: true, rrBi: 100, sendOff: 100, rrSnapP0: 50, rrSnapP: make([]byte, 50)}
	s := &msub{m: m, l677: l677Sub{asked: true, ans: true, rk: 10}}
	m.rrSub = s
	m.mu.Lock()
	if !m.l677AnsLocked(s, false, false) || !s.l677.short {
		t.Fatal("short answer not noted")
	}
	m.mu.Lock()
	_, lost := m.l677RetryFailedLocked()
	m.mu.Unlock()
	if !lost {
		t.Fatal("a failed retry after a short answer must end the conn")
	}
}

// فاز: بذرها زمان پاسخ، گشایش، ناکامی و نوشتن دو سو را جابه‌جا می‌کنند. HS2_L677_SEEDS=از:تا
func TestL677Phase(t *testing.T) {
	from, to := 1, 25
	if v := os.Getenv("HS2_L677_SEEDS"); v != "" {
		fmt.Sscanf(v, "%d:%d", &from, &to)
	}
	setL677(t, os.Getenv("HS2_L677_PHASE_OFF") == "")
	rstBigRing(t)
	setRst(t, true, true) // مانند تولید (HS2_MCONN_RESCUE_RST=1): بایت‌های زیراتصال سبکی که خارج با RREC می‌بندد
	bad := l677Stat.bad.Load()
	t0, s0, i0, l0 := l677Stat.taken.Load(), l677Stat.settled.Load(), l677Stat.ignored.Load(), rs169Stat.lateAns.Load()
	for seed := from; seed <= to; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { l677PhaseOne(t, uint64(seed)) })
	}
	t.Logf("seeds %d..%d: taken %d settled %d ignored %d late %d", from, to, l677Stat.taken.Load()-t0, l677Stat.settled.Load()-s0, l677Stat.ignored.Load()-i0, rs169Stat.lateAns.Load()-l0)
	if n := l677Stat.bad.Load() - bad; n != 0 {
		t.Fatalf("bad %d", n)
	}
}

func l677PhaseOne(t *testing.T, seed uint64) {
	r := rand.New(rand.NewPCG(seed, 677))
	ms := func(n int) time.Duration { return time.Duration(r.IntN(n*1000)) * time.Microsecond }
	setKey145(t, &rescueRetryOn, true)
	setKey145(t, &zduDraining, r.IntN(2) == 0)
	n, iran, exit := newRRPair(t)
	a1, a2, b1, b2, op, rt := ms(60), ms(8), ms(40), ms(40), ms(40)*time.Duration(r.IntN(2)), ms(30)
	fail, again := r.IntN(4) == 0, r.IntN(4) == 0
	n.mu.Lock()
	first := len(n.links) // پیوستن نخست نجات
	n.mu.Unlock()
	jh := &joinHooks{fs: []func(*tLink){
		func(l *tLink) { l.exit.stall(a1); l.iran.stall(a2) },
		func(l *tLink) { l.exit.stall(b1); l.iran.stall(b2); time.Sleep(op) },
	}}
	// پیوستن کوشش دوم تا رسیدن RREC نخست به خارج نمی‌پیوندد: اگر زودتر بپیوندد خارج با همان RREC نخست آن را می‌بندد و
	// ایران با «every sub died» پایان می‌دهد. نقصی کهنه و جدا (l677 VERDICT)؛ زیراتصال سبک چنین محدودیتی ندارد.
	n.hook = func(l *tLink) {
		if jh.hook(l); jh.arm.Load() && l.key != first && len(l.avoid) > 0 {
			for i := 0; i < 1000; i++ {
				exit.mu.Lock()
				ok := exit.rrPhase == 2
				exit.mu.Unlock()
				if ok {
					break
				}
				time.Sleep(time.Millisecond)
			}
		}
	}
	set := rrLiveKeys(iran)
	blackhole(n, set)
	up, down := randBytes(4000+r.IntN(12000), seed*2), randBytes(4000+r.IntN(12000), seed*2+1)
	k1, k2 := 1+r.IntN(3000), 1+r.IntN(3000)
	if _, err := iran.Write(up[:k1]); err != nil {
		t.Fatal(err)
	}
	if _, err := exit.Write(down[:k2]); err != nil {
		t.Fatal(err)
	}
	jh.arm.Store(true)
	rrNow(t, iran, set)
	send := func(m *mConn, p []byte, r *rand.Rand) func() error {
		return func() error {
			for len(p) > 0 {
				k := min(len(p), 1+r.IntN(1500))
				if _, err := m.Write(p[:k]); err != nil {
					return err
				}
				p = p[k:]
				time.Sleep(time.Duration(r.IntN(6000)) * time.Microsecond)
			}
			return nil
		}
	}
	li, lt := r.IntN(2) == 0, ms(30) // زیراتصال سبک دیگری در همان انتظار (موج l675 همه چنین بودند)
	light := func() error {
		if li {
			time.Sleep(lt)
			iran.openLight(nil)
		}
		return nil
	}
	r1, r2 := rand.New(rand.NewPCG(seed, 1)), rand.New(rand.NewPCG(seed, 2))
	retry := func() error {
		time.Sleep(rt)
		n.fail.Store(fail)
		iran.mu.Lock()
		s := iran.rrSub
		iran.rescueRetrySilentLocked(map[any]bool{s.key: true})
		iran.mu.Unlock()
		if again { // پاسخ تکراری، پس از پاسخ نخست
			for i := 0; i < 100; i++ {
				iran.mu.Lock()
				a := s.l677
				iran.mu.Unlock()
				if a.ans {
					if !iran.onRRescueAns(s, a.nak, a.bk, a.rk) {
						return fmt.Errorf("duplicate answer refused")
					}
					break
				}
				time.Sleep(time.Millisecond)
			}
		}
		return nil
	}
	both(t, send(iran, up[k1:], r1), send(exit, down[k2:], r2), retry, light,
		func() error { return readN(exit, up) }, func() error { return readN(iran, down) })
	noExtra(t, iran, exit)
	for _, m := range []*mConn{iran, exit} {
		if e, end := l677Ended(m); end {
			t.Fatalf("ended: %s", e)
		}
	}
	n.fail.Store(false)
	closeAndWait(t, iran, exit)
}

// کوشش دوم ناکام شد و سپس پیوستن نخست پیش از رسیدن پاسخش مرد: مرگش دیگر بی‌صدا نیست (rrAband برداشته شده) و اتصال با
// نجات RST روی لینک تازه بی بایت گم‌شده ادامه می‌یابد.
func TestL677FirstJoinDiesAfterRetryFailed(t *testing.T) {
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprintf("on=%v", on), func(t *testing.T) {
			setL677(t, on)
			rstBigRing(t)
			setRst(t, true, true)
			n, iran, exit, first, req, mid, resp := l677Start(t, time.Hour, 0, true)
			mWaitFor(t, "retry failed", time.Second, func() bool { iran.mu.Lock(); defer iran.mu.Unlock(); return !iran.l677Open && !iran.lightOpening })
			n.fail.Store(false)
			n.hook = nil
			l := n.link(first.key.(int))
			l.iran.cut.Store(true)
			l.exit.cut.Store(true)
			l.iran.Close()
			l.exit.Close()
			if !on { // تنها ثبت رفتار پیشین
				time.Sleep(3 * time.Second)
				e, end := l677Ended(iran)
				t.Logf("off: iran ended %v (%s), live subs %d, received %d", end, e, rstLive(iran), iran.r.next)
				iran.Close()
				exit.Close()
				return
			}
			rs169Finish(t, iran, exit, req, mid, resp)
		})
	}
}
