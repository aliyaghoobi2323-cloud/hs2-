package smux

import (
	"io"
	"testing"
	"time"
)

// The reader takes a whole window under a read deadline in the past: off, its
// UPDs are gone and the download stands; on, it goes on.
func TestL609UpdKeep(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{false: "off", true: "on"}[on], func(t *testing.T) {
			slowOn(t, false)
			o := UpdKeep.Load()
			UpdKeep.Store(on)
			t.Cleanup(func() { UpdKeep.Store(o) })
			cli, srv := slowPair(t)
			s := slowUser(t, cli, srv)
			one := make([]byte, 1)
			io.ReadFull(s, one) // the first UPD: a whole window from here
			waitFor(t, func() bool { return s.buffered() >= 2<<20 }, "a window unread")
			s.SetReadDeadline(time.Unix(1, 0))
			b := make([]byte, 64<<10)
			for s.buffered() > 0 {
				s.Read(b)
			}
			s.SetReadDeadline(time.Now().Add(700 * time.Millisecond))
			_, err := io.ReadFull(s, b)
			if on && err != nil {
				t.Fatalf("the download stands: %v", err)
			}
			if !on && err == nil {
				t.Skip("an update got through the deadline this time") // select is random
			}
		})
	}
}
