package tou

import (
	"slices"
	"testing"
	"time"
)

// The rest between batches is what it says, not the millisecond time.Sleep
// makes of it in an idle process: every packet of a busy path waits for it.
func TestNapExact(t *testing.T) {
	defer func(s string) { napHow = s }(napHow)
	took := func(how string) time.Duration {
		napHow = how
		var z napper
		var ds []time.Duration
		for range 60 {
			t0 := time.Now()
			z.rest(napFor)
			ds = append(ds, time.Since(t0))
		}
		slices.Sort(ds)
		return ds[len(ds)/3] // the host may be busy
	}
	is, was := took(""), took("go")
	t.Logf("%v of %v; by time.Sleep %v", is, napFor, was)
	if is < napFor || is > 700*time.Microsecond {
		t.Errorf("a rest of %v took %v", napFor, is)
	}

	now := time.Now()
	for _, x := range []struct {
		how  string
		pps  int
		want time.Duration
	}{{"", 10000, napFor}, {"go", 10000, napFor}, {"0", 10000, 0}, {"", 1000, 0}} {
		napHow = x.how
		z := napper{from: now}
		var d time.Duration
		for i := range x.pps / 20 { // 50 ms
			d = z.after(now.Add(time.Duration(i+1)*time.Second/time.Duration(x.pps)), 1)
		}
		if d != x.want {
			t.Errorf("HS2_TOU_NAP=%q at %d packets a second: rest %v, want %v", x.how, x.pps, d, x.want)
		}
	}
}
