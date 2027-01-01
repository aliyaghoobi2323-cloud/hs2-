package engine

import (
	"os"
	"strings"
	"time"
)

// l103 HS2_L103_HAND (default on, =0 off; each side for itself): direct and
// split paths through a handover.
//
// From the handover's start the new process has the link listeners, but until
// its 45 s on trial are over the old one is not draining. Then:
//   - Iran: both processes kept connections parked. The id of a split link
//     came on one of the old process, Kharej's half of it at the new one: such
//     a link never worked, and under a filter the path had no other.
//   - Kharej: the old process held the connections Iran had parked until they
//     were of age, and the new one, which knew of no wish yet, dialed every
//     link of the path in plain reverse, the direction that carries nothing.
//
// Now the old process parks nothing and lets go what is parked as soon as the
// listeners have moved (and goes on if the new process fails), and the new one
// knows the wishes from the file the auto directions go through: on those paths
// it waits up to l103Wait for Iran. The same after a restart of Kharej.
var l103Hand = os.Getenv("HS2_L103_HAND") != "0"

// l103Wait: Iran parks within a few seconds; then the old rule (reverse).
const l103Wait = 15 * time.Second

// zduLinksMoved: a new process takes the links that arrive from now on.
func zduLinksMoved() bool { return ZDUDraining() || l103Hand && zduLinkPaused.Load() }

// Release lets every parked connection go; the hub goes on.
func (h *DirectHub) Release() {
	h.mu.Lock()
	var dead []parkedConn
	for _, p := range h.m {
		dead = append(dead, p.q...)
		p.q = nil
	}
	h.n = 0
	h.mu.Unlock()
	for _, x := range dead {
		x.car.Close()
	}
}

// Wishes are the paths Iran wants split or direct, for the next process.
func (h *DirectHub) Wishes() map[string]string {
	if h == nil || !l103Hand {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]string{}
	if h.now().Sub(h.wishAt) < l103Wait { // not seen yet: keep them for the one after
		for k, w := range h.wish {
			out[k] = w
		}
	}
	for k, p := range h.m {
		delete(out, k)
		if (p.want == DirSplit || p.want == DirDirect) && h.now().Sub(p.last) <= directGrace {
			out[k] = p.want
		}
	}
	return out
}

// RestoreWishes gives a new hub the wishes of its predecessor.
func (h *DirectHub) RestoreWishes(w map[string]string) {
	if !l103Hand {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.wish, h.wishAt = map[string]string{}, h.now()
	for k, v := range w {
		if (v == DirSplit || v == DirDirect) && len(h.wish) < directMaxHub {
			h.wish[k] = v
		}
	}
}

// keptWishLocked: what Iran wanted of a path it has not parked on yet.
func (h *DirectHub) keptWishLocked(local, remote string) string {
	if len(h.wish) == 0 || h.now().Sub(h.wishAt) >= l103Wait {
		return ""
	}
	if local != "" && local != "*" {
		return h.wish[local+">"+remote]
	}
	for k, w := range h.wish {
		if strings.HasSuffix(k, ">"+remote) {
			return w
		}
	}
	return ""
}
