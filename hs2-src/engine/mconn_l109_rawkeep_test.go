package engine

import (
	"testing"
	"time"
)

// A raw download whose link dies with its first window unread: the exit's ring
// has to hold all of it although it went out faster than l604's look. Key off
// (and l604 off, as shipped): NAK, and the bytes never come.
func TestL109RawKeep(t *testing.T) {
	for _, c := range []struct {
		name       string
		on, budget bool
		size       int
	}{{"off", false, true, 262144}, {"first window", true, true, 262144}, {"large window", true, true, 1500000}, {"no budget", true, false, 262144}} {
		t.Run(c.name, func(t *testing.T) {
			l597Keys(t, false, true)
			o1, o4, o5, mx := l109On.Load(), l604On.Load(), l543On.Load(), l543Max.Load()
			l109On.Store(c.on)
			l604On.Store(false)
			l543On.Store(true)
			if !c.budget {
				l543Max.Store(l543Stat.mem.Load())
			}
			om := *darkcallMarksP.Load()
			t.Cleanup(func() { l109On.Store(o1); l604On.Store(o4); l543On.Store(o5); l543Max.Store(mx); darkcallMarksSet(om) })
			n, iran, exit := newRescuePair(t)
			a := randBytes(300, 1)
			both(t, func() error { return xfer(iran, a, 1000, 0) }, func() error { return readN(exit, a) })
			b := randBytes(2000, 2)
			both(t, func() error { return xfer(exit, b, 2000, 0) }, func() error { return readN(iran, b) })
			read := exit.rawSent.Load()
			darkcallMarksSet(func(s *msub) (uint32, uint32, bool) { return uint32(exit.rawSent.Load()), uint32(read), true })
			l0 := n.link(0)
			l0.exit.drop.Store(true)
			l0.iran.drop.Store(true)
			mem := l543Stat.mem.Load()
			big := randBytes(c.size, 3)
			if err := xfer(exit, big, 32<<10, 0); err != nil {
				t.Fatal(err)
			}
			want := c.on && c.budget
			exit.wmu.Lock()
			_, covered := exit.ring.get(uint64(read), uint64(exit.rawSent.Load()))
			ring := len(exit.ring.buf)
			exit.wmu.Unlock()
			if covered != want || ring > c.size*3/2+64<<10 {
				t.Fatalf("covered %v, want %v; ring %d KB for %d", covered, want, ring>>10, c.size)
			}
			got := make(chan error, 1)
			go func() { got <- readN(iran, big) }()
			rescueNow(t, iran)
			select {
			case err := <-got:
				if want != (err == nil) {
					t.Fatalf("read: %v", err)
				}
			case <-time.After(3 * time.Second):
				if want {
					t.Fatal("the bytes did not come")
				}
			}
			iran.Close()
			exit.Close()
			b322WaitFor(t, "the budget is given back", func() bool { rescueSweep(time.Now()); return l543Stat.mem.Load() <= mem })
		})
	}
}
