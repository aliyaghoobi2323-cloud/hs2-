package engine

import (
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
)

// HS2_L97_HALFDEAD (default on; split links only, which are off by default).
//
// On the real path about one half in three stops for good after 0 to 250 KB:
// every packet of the sending side is lost, retransmissions included, while the
// other half and the other pairs go on. The receiving side saw only silence and
// took 12 to 14 s. The sending side knows much sooner: it has bytes unacked,
// two timeouts in a row, and not one ack (a duplicate one neither) since. On
// the half a side sends on the peer sends acks and nothing else, so that is
// proof enough; a slow half, or one that loses packets, still brings acks.
//
// So the sender:
//   - tells the peer with a FIN on the other half, which carries none of its
//     data (tlscarrier Split.TellHalfDead). When that half is dead too, the
//     peer finds out by itself, as the sender on it;
//   - closes the link splitHalfHold later, when the peer did not by then.
//
// Either way Iran learns it, gives the link no new connection (degraded: the
// exit is asked for another one) and takes those on it to other links with
// RESCUE, both ends resending from their rings. mconn_splithalf.go has the one
// case RESCUE did not cover, the connections in the middle of their upgrade.
//
// Nothing is done when no other half of the path was heard since: then it is
// the path, and closing its links helps nobody.
var splitHalfOn = envBoolDefault("HS2_L97_HALFDEAD", true)

const (
	splitHalfTick = 100 * time.Millisecond
	splitHalfMin  = time.Second // no ack for this long ...
	splitHalfRTTs = 4           // ... and this many round trips
	splitHalfBack = 2           // ... and timeouts in a row
	splitHalfHold = 5 * time.Second
	splitHalfWarm = 150 * time.Millisecond // a packet from before the stall may still come this late
)

var splitHalfStat struct {
	now                         atomic.Int64 // links with a dead half
	links                       atomic.Uint64
	own, told, held             atomic.Uint64
	hs, hsOpen, hsNo            atomic.Uint64 // Iran: upgrades rescued, on a fresh sub, not possible
	served, servedNak, servedRe atomic.Uint64 // Kharej: ... answered, without the bytes, its own raw writer was stuck
}

func splitHalfLogPart() string {
	s := &splitHalfStat
	if s.links.Load() == 0 {
		return ""
	}
	return fmt.Sprintf(" · split halfdead %v own %d told %d pathheld %d now %d · upgrades rescued %d fresh %d not %d served %d nak %d writer %d", splitHalfOn,
		s.own.Load(), s.told.Load(), s.held.Load(), s.now.Load(), s.hs.Load(), s.hsOpen.Load(), s.hsNo.Load(), s.served.Load(), s.servedNak.Load(), s.servedRe.Load())
}

// splitHeard: when a packet last came on any split link of the path (ctrlNow).
var splitHeard sync.Map // path -> *atomic.Int64

// splitHalfSt is one link's sending half between two looks.
type splitHalfSt struct {
	seen  bool
	acked uint64
	at    int64 // last ack progress, or nothing in flight
}

// step: the half has carried nothing since the returned time (0: it is well).
func (s *splitHalfSt) step(st tcpStat, now int64) int64 {
	if !s.seen || st.unacked == 0 || st.bytesAcked != s.acked {
		s.seen, s.acked, s.at = true, st.bytesAcked, now
		return 0
	}
	since := max(s.at, now-int64(st.lastAck))
	rtt := time.Duration(st.rttUs) * time.Microsecond
	if st.backoff < splitHalfBack || time.Duration(now-since) < max(splitHalfMin, splitHalfRTTs*rtt) {
		return 0
	}
	return since
}

// splitHalfWatch runs beside a split link until it is closed.
func splitHalfWatch(p tlscarrier.Split, mtr *linkMeter, iran bool, end func() error) {
	if !splitHalfOn || p.SendSock() == nil {
		return
	}
	splitHalfStat.links.Add(1)
	v, _ := splitHeard.LoadOrStore(mtr.path, new(atomic.Int64))
	heard := v.(*atomic.Int64)
	t := time.NewTicker(splitHalfTick)
	defer t.Stop()
	var s splitHalfSt
	last, held := ctrlNow(), false
	for {
		select {
		case <-p.Done():
			return
		case <-p.PeerHalfDead():
			select {
			case <-p.Done(): // an ordinary close
				return
			case <-time.After(splitHalfWarm):
			}
			splitHalfStat.told.Add(1)
			splitHalfMark(p, mtr, iran, "the other side's packets on it arrive no more")
			return // the pair closes itself (splitLinger)
		case <-t.C:
		}
		st, ok := tcpStats(p.SendSock())
		if !ok {
			continue
		}
		now := ctrlNow()
		if gap := now - last - 2*int64(splitHalfTick); gap > 0 && s.at != 0 { // this process stood still
			s.at = min(now, s.at+gap)
		}
		last = now
		if h := now - int64(min(st.lastAck, st.rxAge)); st.split && h > heard.Load() {
			heard.Store(h)
		}
		since := s.step(st, now)
		if since == 0 {
			held = false
			continue
		}
		if heard.Load() < since+int64(splitHalfWarm) {
			if !held {
				held = true
				splitHalfStat.held.Add(1)
			}
			continue
		}
		splitHalfStat.own.Add(1)
		p.TellHalfDead()
		splitHalfMark(p, mtr, iran, fmt.Sprintf("this side's packets on it arrive no more (no ack for %v, %d segments out, backoff %d)",
			time.Duration(now-since).Round(time.Millisecond), st.unacked, st.backoff))
		select {
		case <-p.Done():
		case <-time.After(splitHalfHold):
			end()
		}
		return
	}
}

func splitHalfMark(p tlscarrier.Split, mtr *linkMeter, iran bool, why string) {
	if mtr.halfDead.Swap(true) {
		return
	}
	splitHalfStat.now.Add(1)
	log.Printf("lb split: %s: one half of a link is dead: %s; iran=%v port %v; its connections leave it", mtr.path, why, iran, p.SendSock().RemoteAddr())
	go func() {
		<-p.Done()
		splitHalfStat.now.Add(-1)
	}()
}

// splitHalfDead (Iran, rescueWatch): the live links with a dead half. They take
// no new connection, and the exit is asked for others.
func (m *LinkManager) splitHalfDead() map[any]bool {
	if splitHalfStat.now.Load() == 0 {
		return nil
	}
	var out map[any]bool
	fresh := false
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ml := range m.links {
		if ml.mtr == nil || !ml.mtr.halfDead.Load() || !ml.link.Alive() {
			continue
		}
		if out == nil {
			out = map[any]bool{}
		}
		out[ml.link] = true
		if !ml.degraded {
			ml.degraded, fresh = true, true
		}
	}
	if fresh {
		m.b327Bump()
	}
	return out
}
