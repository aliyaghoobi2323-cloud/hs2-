package engine

import "testing"

// l554 HS2_L554_MOVEQ (l554_moveq.go): l553 r12B's "hard move -> only-copy
// reset". The l493 SAFEMOVE rig with SAFEMOVE off (the state past its cap):
// the exit primary stops past b449HardFor, the hard move ends it. Off: the
// conn is reset. On: the sub that takes over gets the primary's chunks and
// every byte arrives, in order, exactly once.
func TestL554MoveQNoReset(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{false: "off", true: "moveq"}[on], func(t *testing.T) {
			old := l554MoveQ.Load()
			l554MoveQ.Store(on)
			t.Cleanup(func() { l554MoveQ.Store(old) })
			// net.Pipe holds nothing written and unread: the peer lacks no
			// byte below the stuck chunk (what the OS ack marks show in prod)
			darkcallMarksSet(func(*msub) (uint32, uint32, bool) { return 0, 0, true })
			t.Cleanup(func() { darkcallMarksSet(darkcallMarksOS) })
			m0 := l554Stat.moves.Load()
			err, hard, _ := l493SafeMoveRunT(t, false, true)
			moves := l554Stat.moves.Load() - m0
			if !on {
				if err == nil || hard == 0 {
					t.Fatalf("off: err=%v hard moves=%d, want the hard move's reset", err, hard)
				}
				return
			}
			if err != nil || moves == 0 {
				t.Fatalf("moveq: err=%v hard moves=%d moveq=%d, want a hard move, its chunks moved and every byte%s", err, hard, moves, l554LogPart())
			}
			t.Logf("moveq: hard %d moves %d%s", hard, moves, l554LogPart())
		})
	}
}

// With SAFEMOVE on (its 20 s cap), a covered move is not held: it runs at
// b449HardFor, nothing is lost, the conn lives.
func TestL554MoveQNoHold(t *testing.T) {
	old := l554MoveQ.Load()
	l554MoveQ.Store(true)
	t.Cleanup(func() { l554MoveQ.Store(old) })
	darkcallMarksSet(func(*msub) (uint32, uint32, bool) { return 0, 0, true })
	t.Cleanup(func() { darkcallMarksSet(darkcallMarksOS) })
	m0, h0 := l554Stat.moves.Load(), l554Stat.noHold.Load()
	err, _, held := l493SafeMoveRunT(t, true, true)
	if err != nil || l554Stat.moves.Load() == m0 || l554Stat.noHold.Load() == h0 || held != 0 {
		t.Fatalf("err=%v moves=%d nohold=%d held=%d, want a covered move not held and every byte%s", err, l554Stat.moves.Load()-m0, l554Stat.noHold.Load()-h0, held, l554LogPart())
	}
}
