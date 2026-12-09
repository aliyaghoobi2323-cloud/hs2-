package engine

import (
	"testing"
	"time"
)

// l513: handshake sub deaths are counted by reason, a third one within the
// same second counts a burst, and a kept handshake's time reaches maxMs/slow.
func TestL513UpgDiag(t *testing.T) {
	m := &mConn{iran: true}
	s := &msub{idx: 2, key: "k1"}
	r0, l0, b0 := l513Stat.refRaw.Load(), l513Stat.refLost.Load(), l513Stat.bursts.Load()
	// the three deaths in one wall second (retry once if the second turns over)
	for try := 0; try < 3; try++ {
		for time.Now().Nanosecond() > 700e6 {
			time.Sleep(10 * time.Millisecond)
		}
		b := l513Stat.bursts.Load()
		m.l513DeathLocked(s, true, "iran")
		m.l513DeathLocked(s, false, "raw1")
		m.l513DeathLocked(s, false, "lost")
		if l513Stat.bursts.Load() > b {
			break
		}
	}
	if l513Stat.refRaw.Load() == r0 || l513Stat.refLost.Load() == l0 {
		t.Fatalf("refused reasons not counted")
	}
	if l513Stat.bursts.Load() == b0 || l513Stat.burstMax.Load() < l513BurstN {
		t.Fatalf("burst not counted: bursts %d max %d", l513Stat.bursts.Load(), l513Stat.burstMax.Load())
	}
	sl := l513Stat.slow.Load()
	m.hsKeptAt = time.Now().Add(-3 * time.Second)
	m.l513DoneLocked()
	if l513Stat.slow.Load() != sl+1 || l513Stat.maxMs.Load() < 3000 {
		t.Fatalf("kept time: slow %d max %d", l513Stat.slow.Load(), l513Stat.maxMs.Load())
	}
	if l513UpgSnap().MaxMs < 3000 {
		t.Fatal("snapshot")
	}
}
