package engine

import (
	"testing"
	"time"

	"github.com/xtaci/smux"
)

// l609Keys: وام و پنجرهٔ کندخوان برای یک آزمون.
func l609Keys(t *testing.T, lendMB int64, slow bool) {
	o, s := smux.LendMax.Load(), smux.SlowWin.Load()
	smux.LendMax.Store(lendMB << 20)
	smux.SlowWin.Store(slow)
	t.Cleanup(func() { smux.LendMax.Store(o); smux.SlowWin.Store(s) })
}

// بودجهٔ وام زیر فشار: نگهبان یخ‌زده‌ها را مانند لینک ایستاده می‌بندد و لینک و کاربر سالم می‌مانند.
func TestL609GuardLendPressed(t *testing.T) {
	l609Keys(t, 8, false)
	r := newWedgeRig(t, true)
	var stuck []*wUser
	for i := 0; i < 5; i++ {
		stuck = append(stuck, r.open(nil))
	}
	healthy := r.open(readAt(0))
	killed := 0
	for i := 0; i < 15 && killed < len(stuck); i++ {
		killed += r.lookFast()
	}
	if killed != len(stuck) || r.edge.IsClosed() || ended(healthy) {
		t.Fatalf("killed %d, link closed %v, healthy ended %v", killed, r.edge.IsClosed(), ended(healthy))
	}
}

// بودجه فراخ: کاربر ایستاده بسته نمی‌شود و کنارش کاربر سالم داده می‌گیرد. (تنها پنجره بس نیست: آنچه پیش از فشار در راه بود می‌رسد.)
func TestL609GuardLendRoomy(t *testing.T) {
	for _, tc := range []struct {
		name string
		mb   int64
		slow bool
	}{{"lend", 256, false}, {"both", 256, true}} {
		t.Run(tc.name, func(t *testing.T) {
			l609Keys(t, tc.mb, tc.slow)
			r := newWedgeRig(t, true)
			var stuck []*wUser
			for i := 0; i < 5; i++ {
				stuck = append(stuck, r.open(nil))
			}
			healthy := r.open(readAt(0))
			for i := 0; i < 10; i++ {
				if k := r.lookFast(); k != 0 {
					t.Fatalf("look %d closed %d paused users on a link that runs", i, k)
				}
			}
			before := healthy.got.Load()
			time.Sleep(time.Second)
			if d := healthy.got.Load() - before; d < 1<<20 {
				t.Fatalf("healthy user moved %d bytes in 1 s", d)
			}
			for _, u := range stuck {
				if ended(u) {
					t.Fatal("a paused user was closed")
				}
			}
		})
	}
}
