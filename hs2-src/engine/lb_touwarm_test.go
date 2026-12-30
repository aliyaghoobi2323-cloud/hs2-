package engine

import (
	"testing"
	"time"
)

func TestTouWarmMarks(t *testing.T) {
	ow, od, on := LBUDPWant, LBUDPDead, touWarmN
	defer func() {
		LBUDPWant, LBUDPDead, touWarmN = ow, od, on
		touStat.warm.Store(0)
		touStat.dead.Store(0)
		touStat.udp.Store(0)
	}()
	touWarmN = 3
	udp, dead := true, false
	LBUDPWant = func(string) (bool, bool) { return udp && !dead, !dead }
	LBUDPDead = func(string) bool { return dead }
	m := &LinkManager{}
	var ls []*fakeLink
	for i := 0; i < 12; i++ {
		l := &fakeLink{alive: true}
		ls = append(ls, l)
		m.links = append(m.links, &managedLink{link: l, id: i, mtr: &linkMeter{path: "a>b", udp: i >= 5}})
	}
	count := func() (w, d int) {
		for _, ml := range m.links {
			if ml.warm {
				w++
				if ml.mtr.udp {
					t.Fatal("a UDP link marked warm")
				}
			}
			if ml.mtr.touDead.Load() {
				d++
			}
		}
		return
	}
	if m.touMark() {
		t.Fatal("died")
	}
	if w, d := count(); w != 3 || d != 0 {
		t.Fatal(w, d)
	}
	// the second copy beside a UDP link goes to the warm lane, one beside a
	// warm link has no other
	skip, healthy := m.dupPathsCoreLocked([]any{avoidKey(ls[7])})
	if !inPaths(healthy, m.links[0]) || inPaths(healthy, m.links[8]) || inPaths(healthy, m.links[4]) || !inPaths(skip, m.links[8]) {
		t.Fatal(skip, healthy)
	}
	if !m.stripeCutLocked(m.links[0]) || !m.steerCutNewLocked(m.links[0]) || m.steerCutNewLocked(m.links[8]) {
		t.Fatal("warm links must come last")
	}
	dead = true
	if !m.touMark() || m.touMark() {
		t.Fatal("the death is told once")
	}
	if w, d := count(); w != 0 || d != 7 {
		t.Fatal(w, d)
	}
	if m.steerCutNewLocked(m.links[0]) || !m.steerCutNewLocked(m.links[8]) {
		t.Fatal("order after the death")
	}
	dead = false
	m.touMark()
	if w, d := count(); w != 3 || d != 0 {
		t.Fatal(w, d)
	}
	// off: no lane, the sets are as before
	touWarmN = 0
	m.touMark()
	if w, _ := count(); w != 0 {
		t.Fatal(w)
	}
	if _, h := m.dupPathsCoreLocked([]any{avoidKey(ls[7])}); h != nil {
		t.Fatal(h)
	}
}

func TestTouOverdue(t *testing.T) {
	for _, c := range []struct {
		st   tcpStat
		want bool
	}{{tcpStat{minRttUs: 40000, lastAck: time.Second}, false}, // nothing on its way
		{tcpStat{unacked: 1, minRttUs: 40000, lastAck: 100 * time.Millisecond}, false},
		{tcpStat{unacked: 1, minRttUs: 40000, lastAck: 130 * time.Millisecond}, true},
		{tcpStat{unacked: 1, minRttUs: 200000, lastAck: 300 * time.Millisecond}, false},
		{tcpStat{unacked: 1, minRttUs: 40000, backoff: 1}, true}} {
		if got := touOverdue(c.st); got != c.want {
			t.Errorf("%+v: %v", c.st, got)
		}
	}
}

// The 1 s tick right after a UDP death: 24 packets unacknowledged, no RTO yet.
func TestTouKeepUnacked(t *testing.T) {
	old := touKick
	t.Cleanup(func() { touKick = old })
	for _, c := range []struct {
		name      string
		on, udp   bool
		age       time.Duration
		unacked   uint32
		wantChunk int
	}{
		{"just died", true, true, 589 * time.Millisecond, 24, 1},
		{"all acknowledged", true, true, 589 * time.Millisecond, 0, 0},
		{"older than the verdict", true, true, 3500 * time.Millisecond, 24, 0},
		{"tcp link", true, false, 589 * time.Millisecond, 24, 0},
		{"off", false, true, 589 * time.Millisecond, 24, 0},
	} {
		touKick = c.on
		m := &mConn{mode: planeLight}
		s := &msub{m: m, dcMtr: &linkMeter{udp: c.udp}, dcSet: true}
		m.subs = []*msub{s}
		now := time.Now()
		s.dcMtr.lastRd.Store(ctrlNow())
		s.lastRecv.Store(monoNano(now))
		m.mu.Lock()
		fx212Keep(m, s, 100)
		s.sent[0].t = now.Add(-c.age)
		m.subAgeTrimLookLocked(now, true, func(*msub) (linkAck, bool) {
			return linkAck{srtt: 40 * time.Millisecond, unacked: c.unacked}, true
		})
		n := len(s.sent)
		m.dropSentLocked(s, n)
		m.mu.Unlock()
		if n != c.wantChunk {
			t.Errorf("%s: %d kept, want %d", c.name, n, c.wantChunk)
		}
	}
}

// The marks of touSlowMark drive the second open: a connection off a dead
// carrier whose new subs stand, and nothing else.
func TestTouStand(t *testing.T) {
	now := time.Now()
	sub := func(udpDead, late bool, heard time.Duration) *msub {
		mtr := &linkMeter{udp: udpDead}
		mtr.touDead.Store(udpDead)
		mtr.touLate.Store(late)
		mtr.touFall.Store(!udpDead)
		mtr.lastRd.Store(ctrlNow())
		s := &msub{rw: &mconnSub{stream: &countedStream{link: &mtcpLink{mtr: mtr}}}}
		s.lastRecv.Store(monoNano(now.Add(-heard)))
		s.lastPush = now
		return s
	}
	silent := sub(false, false, 2*time.Second) // asked, and nothing comes on the link
	dcSubMeter(silent).lastRd.Store(ctrlNow() - int64(2*time.Second))
	quiet := sub(false, false, 2*time.Second) // nothing asked
	dcSubMeter(quiet).lastRd.Store(ctrlNow() - int64(2*time.Second))
	quiet.lastPush = now.Add(-3 * time.Second)
	idle := sub(false, true, 2*time.Second)
	idle.lastPush = now.Add(-3 * time.Second)
	other := sub(false, true, time.Second)
	dcSubMeter(other).touFall.Store(false)
	old, late, fresh, heard := sub(true, false, 3*time.Second), sub(false, true, time.Second), sub(false, true, 100*time.Millisecond), sub(false, false, time.Second)
	for _, c := range []struct {
		name string
		subs []*msub
		want int
	}{
		{"dead only", []*msub{old, old}, 0},
		{"new one stands", []*msub{old, old, late}, 1},
		{"two stand", []*msub{old, late, late}, 2},
		{"just joined", []*msub{old, fresh}, 0},
		{"one of two is fine", []*msub{old, late, heard}, 0},
		{"UDP links gone", []*msub{late}, 1},
		{"peer's side stands", []*msub{silent}, 1},
		{"idle", []*msub{quiet}, 0},
		{"idle on a standing link", []*msub{old, idle}, 0},
		{"another path", []*msub{old, other}, 0},
	} {
		if got := (&mConn{}).touStandLocked(c.subs, now); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
	if touStands(tcpStat{backoff: 1}) || touStands(tcpStat{unacked: 1}) || !touStands(tcpStat{unacked: 1, backoff: 1}) || !touStands(tcpStat{unacked: 1, notsent: touQueue}) {
		t.Error("touStands")
	}
}

func TestTouAvoid(t *testing.T) {
	defer touStat.slow.Store(0)
	touStat.slow.Store(1)
	m := &LinkManager{}
	for i := 0; i < 3; i++ {
		m.links = append(m.links, &managedLink{link: &fakeLink{alive: true}, id: i, mtr: &linkMeter{path: "a>b", udp: i == 2}})
	}
	m.links[0].mtr.touSlow.Store(true)
	if a := m.touAvoid(); len(a) != 1 || !avoided(m.links[0].link, a) || avoided(m.links[1].link, a) {
		t.Fatal(a)
	}
	if !m.steerCutNewLocked(m.links[0]) || m.steerCutNewLocked(m.links[1]) {
		t.Fatal("a standing link comes last")
	}
	m.links[1].mtr.touSlow.Store(true) // no other left: no avoiding
	if a := m.touAvoid(); a != nil {
		t.Fatal(a)
	}
	m.links[2].mtr.touDead.Store(true) // never a link of the dead carrier
	if a := m.touAvoid(); len(a) != 1 || !avoided(m.links[2].link, a) {
		t.Fatal(a)
	}
	or := touRetry
	defer func() { touRetry = or }()
	touRetry = false
	if a := m.touAvoid(); a != nil {
		t.Fatal(a)
	}
}

// A mute plain link goes to the rescue only beside one that works.
func TestTouMute(t *testing.T) {
	od, of := touStat.dead.Load(), touStat.fall.Load()
	defer func() { touStat.dead.Store(od); touStat.fall.Store(of) }()
	touStat.dead.Store(0)
	touStat.fall.Store(2)
	m := &LinkManager{}
	now := ctrlNow()
	for i := 0; i < 3; i++ {
		mtr := &linkMeter{path: "a>b"}
		mtr.touFall.Store(i < 2)
		mtr.lastRd.Store(now)
		m.links = append(m.links, &managedLink{link: &fakeLink{alive: true}, id: i, mtr: mtr})
	}
	if set := m.touSilentLocked(nil); set != nil {
		t.Fatal(set)
	}
	m.links[0].mtr.touOut.Store(true)
	m.links[2].mtr.touOut.Store(true) // not a path whose carrier died
	if set := m.touSilentLocked(nil); len(set) != 1 || !set[m.links[0].link] {
		t.Fatal(set)
	}
	m.links[1].mtr.touOut.Store(true)
	m.links[2].suspect = true
	if set := m.touSilentLocked(nil); set != nil {
		t.Fatal("nowhere to go", set)
	}
}

// The one retry of a rescue join that found no link is kept after a carrier
// death, and used up as before otherwise.
func TestTouRetryKept(t *testing.T) {
	od, or, ok, ofix := touStat.dead.Load(), touRetry, touKick, rs169Fix.Load()
	defer func() { touStat.dead.Store(od); touRetry, touKick = or, ok; rs169Fix.Store(ofix) }()
	rs169Fix.Store(true)
	touKick = true
	for _, c := range []struct {
		on   bool
		dead int64
		used bool
	}{{true, 3, false}, {true, 0, true}, {false, 3, true}} {
		touRetry = c.on
		touStat.dead.Store(c.dead)
		s := &msub{key: "join"}
		m := &mConn{iran: true, lite: true, rscSub: s, rscOld: &msub{key: "old"}, rscRetried: true}
		m.rscPhase, m.lightOpening, s.rrAband = 1, true, true
		m.open = func(mPlane, []any) (mSub, any, error) { return nil, nil, errMConnLost }
		m.rescueRetry(s)
		if m.rscRetried != c.used || s.rrAband || m.lightOpening {
			t.Errorf("%+v: retried %v, abandoned %v, opening %v", c, m.rscRetried, s.rrAband, m.lightOpening)
		}
	}
}
