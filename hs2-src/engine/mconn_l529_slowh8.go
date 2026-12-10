package engine

import (
	"log"
	"os"
	"sync/atomic"
	"time"
)

// l529 HS2_L529_SLOWH8=1 (exit, default off; lab3 l529): the exit's HEDGE8
// wait for a hedge sub on a clearly slow path is cut to HS2_L529_SLOWH8_MS
// (default 2). "Clearly slow": another path's median min_rtt is lower than the
// hedge path's by more than 20 ms and 25 % (the HEDGEFAST/LITEFAST test).
//
// Why (l526/l529 trace, cond c: v4 60 ms one way, v6 37 ms with 0.2 % loss,
// LITEFAST on): Iran's first sub rides v6 and the hedge v4. When the first
// sub's request segment is lost the hedge sub reaches the exit ~23 ms after
// the first sub should have, finds no conn and waits hedge8Wait for a first sub
// that is already late by a full fast-path RTT; that wait (20 ms before
// rc15p9, 8 now) is the whole excess of the role=7 probes at the light p99. A
// first sub on the same slow path as the hedge arrives within jitter, so a
// short wait still keeps the hedge from making those conns.
var (
	l529SlowH8   = os.Getenv("HS2_L529_SLOWH8") == "1"
	l529SlowH8Ms = time.Duration(hedge3EnvU64("HS2_L529_SLOWH8_MS", 2)) * time.Millisecond
	l529SlowH8N  atomic.Uint64
)

func init() {
	if l529SlowH8 && liteHedge8 {
		log.Printf("l529 slowh8: exit hedge wait on a clearly slow path = min(hedge wait, %v)", l529SlowH8Ms)
	}
}

// l529Faster: some other path's median min_rtt is lower than hedgePath's by
// more than 20 ms and 25 %.
func (v *h8aView) l529Faster(hedgePath string) bool {
	if v == nil || hedgePath == "" {
		return false
	}
	h, ok := v.path[hedgePath]
	if !ok {
		return false
	}
	for p, r := range v.path {
		if p != hedgePath && h-r > 20 && h-r > 0.25*h {
			return true
		}
	}
	return false
}

// l529SlowWait: the wait w cut for a hedge sub on a clearly slow path.
func l529SlowWait(w time.Duration, mtr *linkMeter) time.Duration {
	if !l529SlowH8 || mtr == nil || w <= l529SlowH8Ms || !h8aCur.Load().l529Faster(mtr.path) {
		return w
	}
	if n := l529SlowH8N.Add(1); n&(n-1) == 0 { // log at powers of two
		log.Printf("l529 slowh8: hedge wait %v -> %v on slow path %s (n=%d)", w, l529SlowH8Ms, mtr.path, n)
	}
	return l529SlowH8Ms
}
