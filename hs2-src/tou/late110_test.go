package tou

import (
	"testing"
	"time"
)

// A packet overtaken just before the pong's count is not lost: an idle carrier
// whose every count is one short, and the next one too many, loses nothing. A
// real loss still counts in full.
func TestLatePacketIsNoLoss(t *testing.T) {
	run := func(lose uint64) (n, bad uint64) {
		var h health
		now := time.Unix(1e9, 0)
		var top, gone uint64
		for i := range 200 {
			top += 20
			gone += lose
			late := uint64(i % 2)
			h.pong(now, 80*time.Millisecond, false, top, top-gone-late, top)
			now = now.Add(5 * time.Second)
		}
		return h.sentN, h.sentBad
	}
	if n, bad := run(0); n != 199*20 || bad > 1 {
		t.Errorf("nothing lost: %d of %d counted", bad, n)
	}
	if n, bad := run(1); bad < 198 || bad > 200 {
		t.Errorf("1 in 20 lost: %d of %d counted", bad, n)
	}
}
