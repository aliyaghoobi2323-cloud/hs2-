package engine

import (
	"context"
	"strings"
	"testing"
	"time"
)

// l592. Each test is red with its key off (HS2_L592_GOSIGNAL=0, _CUTCHECK=0,
// _SURPLUS=0 in the environment), which is the code before it.

func l592HeldLink() *mcLink {
	l := zduLink(zduInstNew)
	pi := *l.mtr.peerInfo.Load()
	pi.Ext |= capExtZDUHeld
	l.mtr.peerInfo.Store(&pi)
	return l
}

// Gate Z5: 31 old links left by a cut, 24 new ones of an exit still waiting
// for its own need. No new connection may go there before its GO.
func TestL592HeldExitTakesNobody(t *testing.T) {
	zduPhaseKeyOn(t)
	m, _ := zduPool(31, 0)
	m.target.Store(168)
	for i := 0; i < 24; i++ {
		zduAddLinks(m, l592HeldLink())
	}
	zduRefresh(m)
	for i := 0; i < 500; i++ {
		if got := zduNewEdge(m, uint64(i+1)).zduTarget(); got != zduInstOld {
			t.Fatalf("a new conn aimed at the held exit %v", got)
		}
	}
	if n := m.zduPeerOld(); n != 24 {
		t.Fatalf("%d links marked, want the 24 held ones", n)
	}
	m.l592Opened(zduInstNew) // GO: the count rule as before (24 of 31: mix)
	if m.zduMixNow() == nil || m.zduPeerOld() != 0 {
		t.Fatalf("after GO: mix %v marked %d", m.zduMixNow(), m.zduPeerOld())
	}
	zduDropInst(m, zduInstNew)
	zduRefresh(m)
	if cur := m.zduCurrent(); cur != zduInstOld {
		t.Fatalf("new exit gone: current %v", cur)
	}
}

// Every old link gone: a held exit is all there is (as before).
func TestL592HeldExitAlone(t *testing.T) {
	zduPhaseKeyOn(t)
	m, _ := zduPool(2, 0)
	zduAddLinks(m, l592HeldLink())
	zduDropInst(m, zduInstOld)
	zduRefresh(m)
	if cur := m.zduCurrent(); cur != zduInstNew {
		t.Fatalf("current %v", cur)
	}
}

// An exit that never sends the bit (rc15p18) keeps the count rule.
func TestL592OldExitUnchanged(t *testing.T) {
	zduPhaseKeyOn(t)
	m, _ := zduPool(31, 24)
	m.target.Store(168)
	zduRefresh(m)
	if m.zduMixNow() == nil {
		t.Fatal("no mix with an exit without the bit")
	}
}

// The held bit is in the exit's answer only before GO, and a message with it
// reads the same otherwise.
func TestL592HeldBitOnWire(t *testing.T) {
	setZDU(t, true)
	zduHoldCleanup(t)
	held := func() bool { pi := (KharejConfig{}).info(9); return pi.zduHeld() }
	if held() {
		t.Fatal("held without a hand-off")
	}
	ZDUHoldUsers()
	pi := (KharejConfig{}).info(9)
	got, err := readInfo(strings.NewReader(string(encodeInfo(pi))))
	if err != nil || !got.zduHeld() || got.Inst != pi.Inst || got.MaxLinks != 9 {
		t.Fatalf("%+v %v", got, err)
	}
	ZDUOpenUsers()
	if held() {
		t.Fatal("still held after GO")
	}
}

func l592Reg(t *testing.T, b *LB) {
	lbSeedReg.mu.Lock()
	saved := lbSeedReg.lbs
	lbSeedReg.lbs = []*LB{b}
	lbSeedReg.mu.Unlock()
	zduLMs.mu.Lock()
	lms := zduLMs.l
	zduLMs.l = nil
	zduLMs.mu.Unlock()
	eo := zduExitPoolRef.Swap(nil)
	at := l592HeldAt.Swap(0)
	t.Cleanup(func() {
		lbSeedReg.mu.Lock()
		lbSeedReg.lbs = saved
		lbSeedReg.mu.Unlock()
		zduLMs.mu.Lock()
		zduLMs.l = lms
		zduLMs.mu.Unlock()
		zduExitPoolRef.Store(eo)
		l592HeldAt.Store(at)
	})
}

// Two of three paths cut: neither side starts; one of three: both go on.
func TestL592WideCutRefuses(t *testing.T) {
	withAuto2(t)
	now := time.Unix(9000, 0)
	b := seedTestLB(t, &now)
	l592Reg(t, b)
	seedFeed(b, &now, 3, 0.003, 0.003, 0.003)
	if s := ZDUStartCheck() + ZDUGiveUp(0, 10); s != "" {
		t.Fatalf("healthy: %q", s)
	}
	seedFeed(b, &now, 3, 0.003, 0.4, 0.003)
	if c, a := b.cutWeight(); c != 33 || a != 100 {
		t.Fatalf("one path cut: %d of %d", c, a)
	}
	if s := ZDUStartCheck() + ZDUGiveUp(0, 10); s != "" {
		t.Fatalf("one of three paths cut: %q", s)
	}
	seedFeed(b, &now, 4, 0.003, 0.4, 0.4)
	if ZDUStartCheck() == "" || ZDUGiveUp(5, 10) == "" {
		t.Fatalf("two of three paths cut: start %q give up %q", ZDUStartCheck(), ZDUGiveUp(5, 10))
	}
	if s := ZDUGiveUp(10, 10); s != "" {
		t.Fatalf("gave up with its links there: %q", s)
	}
}

// Fewer live links than the new process needs: no start.
func TestL592FewLinksRefuse(t *testing.T) {
	setZDU(t, true)
	now := time.Unix(9000, 0)
	l592Reg(t, seedTestLB(t, &now))
	m, _ := zduPool(5, 0)
	m.target.Store(12)
	zduLMs.mu.Lock()
	zduLMs.l = []*LinkManager{m}
	zduLMs.mu.Unlock()
	if ZDUStartCheck() == "" {
		t.Fatal("5 links alive, need 6: started")
	}
	m.target.Store(10)
	if s := ZDUStartCheck(); s != "" {
		t.Fatal(s)
	}
	// a path Iran's judge has cut: its links are alive but do not count
	m.steer = newSteerState()
	m.mu.Lock()
	st := m.steer
	if st == nil || st.judge == nil {
		m.mu.Unlock()
		t.Fatal("no steer judge")
	}
	st.judge.path(mlPath(m.links[0])).cut = true
	m.mu.Unlock()
	if ZDUStartCheck() == "" {
		t.Fatal("every link on a cut path: started")
	}
}

// A user held for l592HeldMax (an older Iran) ends the wait.
func TestL592HeldUserEndsWait(t *testing.T) {
	setZDU(t, true)
	zduHoldCleanup(t)
	now := time.Unix(9000, 0)
	l592Reg(t, seedTestLB(t, &now))
	old := l592HeldMax
	l592HeldMax = 50 * time.Millisecond
	t.Cleanup(func() { l592HeldMax = old })
	ZDUHoldUsers()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if s := ZDUGiveUp(1, 10); s != "" {
		t.Fatal(s)
	}
	go zduWaitGO(ctx)
	eventually(t, "give up", func() bool { return ZDUGiveUp(1, 10) != "" })
}

// Production (t2, 2026-12-23): the exit held more links than the old Iran's
// boost asked for, dialed nothing, and the new Iran had 0 links after 20 s.
func TestL592BoostWithSurplusExit(t *testing.T) {
	setZDU(t, true)
	zduResetExitStat(t)
	b0 := zduExitBootN.Load()
	zp := newZDUExitPool(t, 1, 100)
	zp.setIran(zduInstOld)
	zp.setTarget(25)
	eventually(t, "25 links", func() bool { return zp.liveOf(zduInstOld, false) == 25 })
	zp.setTarget(7) // Iran wants 7; links with users stay
	zp.setTarget(8)
	time.Sleep(50 * time.Millisecond)
	if n := zduExitBootN.Load() - b0; n != 0 {
		t.Fatalf("%d spares without a boost", n)
	}
	zp.setIran(zduInstNew)
	zp.setTarget(16) // rc15p18 Iran's boost 8+8, below the 25 held
	eventually(t, "boot links on the new Iran", func() bool { return zp.liveOf(zduInstNew, false) == zduExitBoot })
	zp.setTarget(16)
	time.Sleep(50 * time.Millisecond)
	if n := zduExitBootN.Load() - b0; n != zduExitBoot {
		t.Fatalf("boot spares %d", n)
	}
	sendCtl(t, zp.exitPool, zp.meterOf(zduInstNew), 8)
	eventually(t, "8 new links", func() bool { return zp.liveOf(zduInstNew, false) == 8 })
	zp.setTarget(8)
	if zp.exitPool.l592Lo != 0 {
		t.Fatal("the episode did not end with the boost")
	}
}

// The boost of this Iran asks an older exit for more than the links it holds.
func TestL592BoostCountsAlive(t *testing.T) {
	setZDU(t, true)
	m, _ := zduPool(25, 0)
	m.target.Store(7)
	zduLMs.mu.Lock()
	saved := zduLMs.l
	zduLMs.l = []*LinkManager{m}
	zduLMs.mu.Unlock()
	t.Cleanup(func() { zduLMs.mu.Lock(); zduLMs.l = saved; zduLMs.mu.Unlock() })
	ZDUBoost(true)
	if n := m.ctlTarget(); n <= 25 {
		t.Fatalf("boosted ask %d for an exit with 25 links", n)
	}
	ZDUBoost(false)
	if n := m.ctlTarget(); n != 7 {
		t.Fatal(n)
	}
}

// l603: ZDUCutCheck names only what a cut explains: a pool that is merely
// short of links is no cut; links on a path the judge cut are.
func TestL603CutCheck(t *testing.T) {
	setZDU(t, true)
	now := time.Unix(9000, 0)
	l592Reg(t, seedTestLB(t, &now))
	m, _ := zduPool(5, 0)
	m.target.Store(12)
	zduLMs.mu.Lock()
	zduLMs.l = []*LinkManager{m}
	zduLMs.mu.Unlock()
	if s := ZDUCutCheck(); s != "" || ZDUStartCheck() == "" {
		t.Fatalf("5 of 12 links, no cut: cut check %q, start check %q", s, ZDUStartCheck())
	}
	m.steer = newSteerState()
	m.mu.Lock()
	m.steer.judge.path(mlPath(m.links[0])).cut = true
	m.mu.Unlock()
	if ZDUCutCheck() == "" {
		t.Fatal("too few good links and a cut path: not named")
	}
	// enough good links (the exit replaced the cut ones): named while most paths are cut
	m.mu.Lock()
	m.steer.judge.p[mlPath(m.links[0])].cut = false
	m.steer.judge.path("x").cut = true
	m.mu.Unlock()
	m.target.Store(8)
	if s := ZDUCutCheck(); s != "" {
		t.Fatalf("one of two paths cut, enough links: %q", s)
	}
	m.mu.Lock()
	m.steer.judge.path("y").cut = true
	m.mu.Unlock()
	if s := ZDUCutCheck(); s != "2 of 3 paths are cut" {
		t.Fatalf("two of three paths cut: %q", s)
	}
}

func TestL603CutCheckWide(t *testing.T) {
	withAuto2(t)
	now := time.Unix(9000, 0)
	b := seedTestLB(t, &now)
	l592Reg(t, b)
	seedFeed(b, &now, 3, 0.003, 0.4, 0.003)
	if s := ZDUCutCheck(); s != "" {
		t.Fatalf("one of three paths: %q", s)
	}
	seedFeed(b, &now, 4, 0.003, 0.4, 0.4)
	if ZDUCutCheck() == "" {
		t.Fatal("two of three paths cut")
	}
}
