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
func TestPingTimes(t *testing.T) {
	rnd := rand.New(rand.NewSource(2))
	for _, loss := range []float64{.05, .15} {
		last, worst := time.Duration(0), time.Duration(0)
		tries, next := 0, time.Duration(0)
		for at := time.Duration(0); at < 30*24*time.Hour; at += pingGap(0) {
			if at < next {
				continue
			}
			if rnd.Float64() >= loss && rnd.Float64() >= loss {
				worst, last, tries = max(worst, at-last), at, 0
			} else {
				tries++
			}
			next = at + fullGap(tries)
		}
		if worst >= fullPingOK {
			t.Errorf("loss %v: %v without a full-size answer", loss, worst)
		}
	}
	for _, c := range []struct{ silent, lo, hi time.Duration }{{0, pingMin, pingMax}, {40 * time.Second, 4 * time.Second, 7 * time.Second}, {time.Hour, quietMax * 3 / 4, quietMax}} {
		seen := map[time.Duration]bool{}
		for k := 0; k < 1000; k++ {
			g := pingGap(c.silent)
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
