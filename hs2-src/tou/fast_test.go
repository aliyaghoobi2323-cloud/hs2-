package tou

import (
	"math/rand"
	"testing"
	"time"
)

// fastSim plays the ping loop's rule over a path with the given loss each way
// and jitter, until the carrier is called down or d has passed.
func fastSim(rnd *rand.Rand, loss float64, jitter, d time.Duration, data bool, cut time.Duration) (down time.Duration) {
	l := &link{p: &PathConfig{downAfter: 4 * time.Second}}
	t0 := time.Unix(1e9, 0)
	l.h.pong(t0, 40*time.Millisecond, true, 1, 1, 0)
	type ev struct{ at, rtt time.Duration }
	var fly []ev
	next := time.Duration(0)
	for at := time.Duration(0); at < d; at += fastMin + time.Duration(rnd.Int63n(int64(fastMax-fastMin))) {
		now := t0.Add(at)
		if data {
			l.c.TxPkts.Add(1)
		}
		keep := fly[:0]
		for _, e := range fly {
			if e.at <= at {
				l.h.pong(now, e.rtt, false, 1, 1, l.c.TxPkts.Load())
			} else {
				keep = append(keep, e)
			}
		}
		fly = keep
		hurry, dn := l.hurry(now)
		if dn {
			return at
		}
		if at >= next {
			next, hurry = at+pingMin+time.Duration(rnd.Int63n(int64(pingMax-pingMin))), true
		}
		if hurry {
			l.h.sent(now)
			if (cut == 0 || at < cut) && rnd.Float64() >= loss && rnd.Float64() >= loss {
				rtt := 40*time.Millisecond + time.Duration(rnd.Int63n(int64(jitter)+1))
				fly = append(fly, ev{at + rtt, rtt})
			}
		}
	}
	return -1
}

func TestFastDown(t *testing.T) {
	old := FastDown
	defer func() { FastDown = old }()
	FastDown = 1500 * time.Millisecond
	rnd := rand.New(rand.NewSource(1))
	for _, loss := range []float64{0, .05, .15} {
		if at := fastSim(rnd, loss, 100*time.Millisecond, 24*time.Hour, true, 0); at >= 0 {
			t.Errorf("loss %v: called down after %v", loss, at)
		}
	}
	for i := 0; i < 200; i++ {
		cut := 10*time.Second + time.Duration(i)*7*time.Millisecond
		if at := fastSim(rnd, .15, 50*time.Millisecond, time.Minute, true, cut); at < cut || at > cut+2*time.Second {
			t.Fatalf("cut at %v, down at %v", cut, at)
		}
	}
	if at := fastSim(rnd, 0, 0, time.Minute, false, 10*time.Second); at >= 0 {
		t.Fatal("no data on its way, still called down early")
	}
	FastDown = 0
	if at := fastSim(rnd, 0, 0, time.Minute, true, 10*time.Second); at >= 0 {
		t.Fatal("key off")
	}
}

// The full-size test must not call a good path bad under loss, and the control
// packets keep no period.
//
// A lost full-size ping is followed by the next within againMax and a ping gap,
// so fullPingOK without an answer takes at least fullMiss of them lost in a
// row: then the path's loss is at work, no timer. Of 200 seeds of 30 days each
// 15 % each way gave 5 (12 to 16 lost in a row; 3.0 expected from the loss
// alone) and 5 % none; here a day each, and 25 %, where it is common, to see the
// rule at work.
func TestPingTimes(t *testing.T) {
	const fullMiss = int((fullPingOK - fullMax - pingMax) / (againMax + pingMax))
	const days = 1
	x := uint64(1)
	next64 := func() uint64 { // splitmix64: many draws
		x += 0x9e3779b97f4a7c15
		z := (x ^ x>>30) * 0xbf58476d1ce4e5b9
		z = (z ^ z>>27) * 0x94d049bb133111eb
		return z ^ z>>31
	}
	chance := func() float64 { return float64(next64()>>11) / (1 << 53) }
	between := func(a, b time.Duration) time.Duration { return a + time.Duration(next64()%uint64(b-a)) }
	for _, loss := range []float64{.05, .15, .25} {
		long, least := 0, 1000
		for seed := int64(1); seed <= 200; seed++ {
			x = uint64(seed) << 32
			last, next, tries := time.Duration(0), time.Duration(0), 0
			for at := time.Duration(0); at < days*24*time.Hour; at += pingGapBy(between, 0) {
				if at < next {
					continue
				}
				if chance() >= loss && chance() >= loss {
					if at-last >= fullPingOK {
						long++
						least = min(least, tries)
						if tries < fullMiss {
							t.Errorf("loss %v seed %d: %v without an answer though only %d were lost", loss, seed, at-last, tries)
						}
					}
					last, tries = at, 0
				} else {
					tries++
				}
				next = at + fullGapBy(between, tries)
			}
		}
		t.Logf("loss %v: %d times in %d days, at least %d lost in a row", loss, long, 200*days, least)
		if limit := map[float64]int{.05: 0, .15: 2}[loss]; loss < .25 && long > limit {
			t.Errorf("loss %v: %d times %v without a full-size answer, at most %d expected", loss, long, fullPingOK, limit)
		} else if loss == .25 && long < 10 {
			t.Errorf("loss %v: only %d cases to look at", loss, long)
		}
	}
	for _, c := range []struct{ silent, lo, hi time.Duration }{{0, pingMin, pingMax}, {40 * time.Second, 4 * time.Second, 7 * time.Second}, {time.Hour, quietMax * 3 / 4, quietMax}} {
		seen := map[time.Duration]bool{}
		for k := 0; k < 1000; k++ {
			g := pingGapBy(between, c.silent)
			if g < c.lo || g > c.hi {
				t.Fatalf("silent %v: gap %v", c.silent, g)
			}
			seen[g/time.Millisecond] = true
		}
		if len(seen) < 200 {
			t.Errorf("silent %v: only %d different gaps", c.silent, len(seen))
		}
	}
}
