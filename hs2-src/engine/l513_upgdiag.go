package engine

import (
	"log"
	"sync/atomic"
	"time"
)

// l513 upgrade-death diagnostics (HS2_L513_UPGDIAG, default on; counters and
// rate-limited log lines only, no behaviour change, no wire change).
//
// Why: lab3 l504b run b5B had 6 light probes fail within 1.2 s together with 9
// "b449j upgsafe" lines (the raw -> records handshake's second sub dying, up to
// try 3); lab1 l513 could not reproduce it. The b449j totals say how many
// handshake sub deaths were kept, not whether they come in bursts, how long a
// kept handshake gated the connection's data (the first sub carries nothing
// until the handshake ends), or why a death was refused (refused deaths end the
// connection without any log line). This adds:
//   - refused reasons: raw1 (the first sub dead / the dead sub was the first),
//     lost (a chunk without a copy, not resent), tries (upgSafeTries used up),
//     closing; one log line per second at most, with the suppressed count;
//   - kept handshake time: from the first kept death to step 3/4 (max ms, and
//     how many took over upgSafeSlow — light data is gated that long);
//   - bursts: wall seconds with >= l513BurstN handshake sub deaths (kept or
//     refused, all connections); one log line per such second, with the
//     dying sub's link key, so a single link taking several new connections'
//     handshakes shows as the same key.
var l513UpgDiag atomic.Bool

func init() { l513UpgDiag.Store(envBoolDefault("HS2_L513_UPGDIAG", true)) }

const (
	l513BurstN  = 3
	upgSafeSlow = 2 * time.Second
)

var l513Stat struct {
	refRaw, refLost, refTries, refClosing atomic.Uint64
	slow                                  atomic.Uint64 // kept handshakes that took > upgSafeSlow
	maxMs                                 atomic.Uint64 // the longest kept handshake (ms)
	bursts                                atomic.Uint64 // seconds with >= l513BurstN handshake sub deaths
	burstMax                              atomic.Uint64 // the most handshake sub deaths in one second
	sec, n                                atomic.Int64  // the current second and its deaths
	logSec, logSup                        atomic.Int64  // refused log rate limit
}

// l513DeathLocked: a handshake sub death (kept or refused) on s. Caller holds m.mu.
func (m *mConn) l513DeathLocked(s *msub, kept bool, why string) {
	if !l513UpgDiag.Load() {
		return
	}
	now := time.Now().Unix()
	if old := l513Stat.sec.Load(); old != now && l513Stat.sec.CompareAndSwap(old, now) {
		l513Stat.n.Store(0)
	}
	n := l513Stat.n.Add(1)
	for {
		mx := l513Stat.burstMax.Load()
		if uint64(n) <= mx || l513Stat.burstMax.CompareAndSwap(mx, uint64(n)) {
			break
		}
	}
	if n == l513BurstN {
		l513Stat.bursts.Add(1)
		log.Printf("l513 upgdiag burst: %d+ handshake sub deaths within 1 s (now %x iran=%v sub %d link %v kept=%v %s)", l513BurstN, m.id&0xffffff, m.iran, s.idx, s.key, kept, why)
	}
	if kept {
		return
	}
	switch why {
	case "raw1":
		l513Stat.refRaw.Add(1)
	case "lost":
		l513Stat.refLost.Add(1)
	case "tries":
		l513Stat.refTries.Add(1)
	default:
		l513Stat.refClosing.Add(1)
	}
	if old := l513Stat.logSec.Load(); old != now && l513Stat.logSec.CompareAndSwap(old, now) {
		log.Printf("l513 upgdiag %x: handshake sub %d death refused (%s, iran=%v tries=%d), connection ends; %d more suppressed", m.id&0xffffff, s.idx, why, m.iran, m.hsTries, l513Stat.logSup.Swap(0))
	} else {
		l513Stat.logSup.Add(1)
	}
}

// l513DoneLocked: a kept handshake ended normally. Caller holds m.mu.
func (m *mConn) l513DoneLocked() {
	if !l513UpgDiag.Load() || m.hsKeptAt.IsZero() {
		return
	}
	d := time.Since(m.hsKeptAt)
	ms := uint64(d.Milliseconds())
	for {
		mx := l513Stat.maxMs.Load()
		if ms <= mx || l513Stat.maxMs.CompareAndSwap(mx, ms) {
			break
		}
	}
	if d > upgSafeSlow {
		l513Stat.slow.Add(1)
	}
}

// L513UpgSnap: HS2_L513_UPGDIAG totals since start (status JSON
// "b449j_upgsafe", next to the b449j names).
type L513UpgSnap struct {
	RefRaw, RefLost, RefTries, RefClosing, Slow, MaxMs, Bursts, BurstMax uint64
}

func l513UpgSnap() L513UpgSnap {
	return L513UpgSnap{RefRaw: l513Stat.refRaw.Load(), RefLost: l513Stat.refLost.Load(), RefTries: l513Stat.refTries.Load(),
		RefClosing: l513Stat.refClosing.Load(), Slow: l513Stat.slow.Load(), MaxMs: l513Stat.maxMs.Load(),
		Bursts: l513Stat.bursts.Load(), BurstMax: l513Stat.burstMax.Load()}
}
