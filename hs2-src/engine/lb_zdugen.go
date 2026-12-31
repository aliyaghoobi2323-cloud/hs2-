package engine

// lbZDUGen: HS2_LB_ZDUGEN=1 (the dialing side with HS2_ZDU; loadEnvKeys; off
// by default) — the balancer's per-path link counts leave out the links of an
// older peer process.
//
// The exit pool already counts only the current Iran process toward its
// target (curSlotsLocked, zdu_exit.go), but the balancer that places those
// dials counted every link on a path. After the rc15p32 upgrade (2026-12-31
// 03:34 UTC) the draining process held 24 links on one IPv4, that path looked
// far over its share, and the new process got none there until the drain
// ended at 04:03. The same showed after rc15p31.
//
// A link whose edge announced no instance is never left out, and with no
// older link the counts are b.links itself.
var lbZDUGen bool

// curInstLocked: the newest peer instance among the held links; none with the
// key off (zduOlder is then never true). Caller holds b.mu.
func (b *LB) curInstLocked() (cur zduInst) {
	if !lbZDUGen || !zduOn.Load() {
		return
	}
	for k := range b.held {
		if h := b.hooks[k]; h.mtr != nil {
			if pi := h.mtr.peerInfo.Load(); pi.zdu() && pi.Inst.newer(cur) {
				cur = pi.Inst
			}
		}
	}
	return
}

// curLinksLocked is b.links without the live links of an older peer process
// (dials in flight stay counted: they land on the new one). Read-only: it may
// be b.links. Caller holds b.mu.
func (b *LB) curLinksLocked() []int {
	cur := b.curInstLocked()
	if !cur.known() {
		return b.links
	}
	out := b.links
	for k, i := range b.held {
		if zduOlder(b.hooks[k].mtr, cur) {
			if &out[0] == &b.links[0] {
				out = append([]int(nil), b.links...)
			}
			out[i]--
		}
	}
	return out
}
