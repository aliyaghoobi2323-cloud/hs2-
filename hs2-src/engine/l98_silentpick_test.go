package engine

import (
	"testing"
	"time"
)

func l98Lab(t *testing.T, on bool, paths ...string) (*LinkManager, []*mcLink, func(i int, rd, wr, ps time.Duration)) {
	o, b := l98On.Load(), b399On.Load()
	l98On.Store(on)
	b399On.Store(true)
	t.Cleanup(func() { l98On.Store(o); b399On.Store(b) })
	m, ls := pathLinks(paths...)
	set := func(i int, rd, wr, ps time.Duration) { // چه مدت پیش
		now := ctrlNow()
		ls[i].mtr.lastRd.Store(now - int64(rd))
		ls[i].mtr.lastWr.Store(now - int64(wr))
		ls[i].mtr.pendSince.Store(now - int64(ps))
	}
	return m, ls, set
}

// TestL98StalledToSilent: l573 از مسیری با مکث ۴۰۰ میلی‌ثانیه به تنها مسیر دیگر می‌رود که ۱۲ ثانیه ساکت است.
func TestL98StalledToSilent(t *testing.T) {
	for _, on := range []bool{false, true} {
		m, ls, set := l98Lab(t, on, "a>x", "a>x", "b>x", "b>x")
		withL573(t, true, func(*msub) bool { return true })
		for i := range 2 {
			set(i, 400*time.Millisecond, 100*time.Millisecond, 380*time.Millisecond)
			m.links[i].b399Stall.Store(true)
			set(2+i, 12*time.Second, 100*time.Millisecond, 12*time.Second)
		}
		e := &mconnEdge{lm: m}
		l, _ := e.l573FirstPick(ls[0], func() {})
		if l != Link(ls[2]) && l != Link(ls[3]) {
			t.Fatal("l573 kept the stalled path")
		}
		l, _ = e.l98FirstPick(l, func() {})
		if fresh := l == Link(ls[0]) || l == Link(ls[1]); fresh != on {
			t.Fatalf("key %v: fresh path %v", on, fresh)
		}
	}
}

// TestL98Keeps: لینک بی‌کار کنار نمی‌رود؛ با سکوت برابر، یا تنها لینک نخوانده یا ناکام، گزینش می‌ماند.
func TestL98Keeps(t *testing.T) {
	m, ls, set := l98Lab(t, true, "a>x", "b>x")
	e := &mconnEdge{lm: m}
	same := func(what string) {
		t.Helper()
		if l, _ := e.l98FirstPick(ls[0], func() { t.Fatal(what + ": released") }); l != Link(ls[0]) {
			t.Fatal(what + ": moved")
		}
	}
	set(1, time.Millisecond, time.Second, time.Second)
	set(0, time.Minute, 2*time.Minute, 2*time.Minute)
	same("idle link")
	set(0, time.Minute, 10*time.Millisecond, 10*time.Millisecond)
	same("idle link that just wrote")
	set(0, 12*time.Second, 0, 12*time.Second)
	set(1, 11*time.Second, 0, 11*time.Second)
	same("both silent")
	ls[1].mtr.lastRd.Store(0)
	same("the other never read")
	set(1, time.Millisecond, time.Second, time.Second)
	e.failed = []Link{ls[1]}
	same("the other failed")
	e.failed = nil
	n := 0
	if l, _ := e.l98FirstPick(ls[0], func() { n++ }); l != Link(ls[1]) || n != 1 {
		t.Fatal("stayed on the silent link")
	}
	set(0, time.Millisecond, time.Second, time.Second)
	ls[0].mtr.ctrlWait.Store(ctrlNow() - int64(30*time.Second)) // می‌شنود، ولی پینگش ۳۰ ثانیه پشت صف است
	if l, _ := e.l98FirstPick(ls[0], func() {}); l != Link(ls[1]) {
		t.Fatal("stayed on the link with an old ping")
	}
}

type l98AckedLink struct{ *mcLink }

func (l98AckedLink) tcpStats() (tcpStat, bool) { return tcpStat{}, true }

// TestL98AckedIdle: واپسین نوشتن پس از خواندن بود و پاسخ نمی‌خواست، ولی TCP چیزی بی‌تأیید ندارد: لینک سالم می‌ماند.
func TestL98AckedIdle(t *testing.T) {
	m, ls, set := l98Lab(t, true, "a>x", "b>x")
	set(0, 2*time.Second, 2*time.Second-time.Microsecond, 2*time.Second-time.Microsecond)
	set(1, time.Millisecond, time.Second, time.Second)
	l := l98AckedLink{ls[0]}
	m.links[0].link = l
	if got, _ := (&mconnEdge{lm: m}).l98FirstPick(l, func() {}); got != Link(l) {
		t.Fatal("moved off an idle link")
	}
}
