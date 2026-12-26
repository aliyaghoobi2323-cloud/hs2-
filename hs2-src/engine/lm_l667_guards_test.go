package engine

import (
	"testing"
	"time"
)

// دو لینک ارسال‌ایستاده و شنوا؛ یکی را نگهبان دیگری (health) پیش‌تر برداشته است: l655 نه آن را دوباره می‌خواهد
// و نه از سقف مشترک (اینجا یک) می‌گذرد. با TXSTALL و TXMARK (l664At روی همان لینک‌ها) هم نشان l655 همان است،
// چون lastRd خام را می‌خواند.
func TestL667SharedReplaceCap(t *testing.T) {
	for _, other := range []bool{false, true} {
		setL655(t, true)
		a, b := newL576Link("10.0.0.1"), newL576Link("10.0.0.2")
		lm, add := l576Pool(a, b)
		add()
		st := tcpStat{bytesAcked: 1, unacked: 9, rtoUs: 22e6, minRttUs: 80e3}
		sts := map[*managedLink]*l655St{}
		now := ctrlNow()
		lm.links[0].degraded = other
		r0 := l655Stat.replaced.Load()
		for e := now + int64(5*time.Second); now < e; {
			now += int64(l655Tick)
			for _, l := range []*l576Link{a, b} {
				l.mtr.lastRd.Store(now)
				l.mtr.l664At.Store(now - int64(time.Second)) // حکم TXMARK
			}
			lm.l655Pass(sts, now, func(Link) (tcpStat, bool) { return st, true })
		}
		if !l655Stuck(a.mtr) || !l655Stuck(b.mtr) {
			t.Fatal("نشان l655 نباید با l664At عوض شود")
		}
		want := uint64(1)
		if other {
			want = 0
		}
		if g := l655Stat.replaced.Load() - r0; g != want {
			t.Fatalf("نگهبان دیگر %v: جایگزینی %d، انتظار %d", other, g, want)
		}
		lm.links = nil
		lm.l655Pass(sts, now, func(Link) (tcpStat, bool) { return st, true })
	}
}
