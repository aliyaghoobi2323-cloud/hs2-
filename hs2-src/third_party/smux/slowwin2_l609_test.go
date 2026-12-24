package smux

import (
	"math/rand"
	"sync/atomic"
	"testing"
	"time"
)

// Users that read in bursts, pause, and speed up, 40 at once: no stream may
// stop for good (a lost or late UPD leaves both sides waiting).
func TestL609NoDeadlock(t *testing.T) {
	slowOn(t, true)
	o := LendMax.Load()
	LendMax.Store(256 << 20)
	t.Cleanup(func() { LendMax.Store(o) })
	cli, srv := slowPair(t)
	caps0 := slowCaps.Load()
	var stop atomic.Bool
	type u struct {
		s  *Stream
		at atomic.Int64
	}
	us := make([]*u, 40)
	done := make(chan struct{}, len(us))
	for i := range us {
		x := &u{s: slowUser(t, cli, srv)}
		us[i] = x
		x.at.Store(nowNano())
		r := rand.New(rand.NewSource(int64(i)))
		go func() {
			defer func() { done <- struct{}{} }()
			p := &patReader{t: t, s: x.s}
			b := make([]byte, 32<<10)
			for !stop.Load() {
				n := r.Intn(3 << 20)
				for k := 0; k < n && !stop.Load(); {
					m := p.read(b)
					if m == 0 {
						return
					}
					k += m
					x.at.Store(nowNano())
					if i%2 == 0 {
						time.Sleep(time.Duration(r.Intn(20)) * time.Millisecond)
					}
				}
				time.Sleep(time.Duration(r.Intn(300)) * time.Millisecond)
				x.at.Store(nowNano())
			}
		}()
	}
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end) && !t.Failed(); time.Sleep(100 * time.Millisecond) {
		for i, x := range us {
			if d := nowNano() - x.at.Load(); d > 3e9 {
				x.s.bufferLock.Lock()
				t.Errorf("user %d got nothing for %.1f s: read %d incr %d unread %d cap %d win %d limit %d recv %d updSeq %d updSent %d", i, float64(d)/1e9, x.s.numRead, x.s.incr, x.s.slow.unread, x.s.slow.win.Load(), x.s.aw.win, x.s.aw.limit, x.s.aw.numRecv, x.s.updSeq, x.s.updSent)
				x.s.bufferLock.Unlock()
			}
		}
	}
	if slowCaps.Load() == caps0 {
		t.Error("nothing capped: nothing tested")
	}
	stop.Store(true)
	for range us {
		<-done
	}
}
