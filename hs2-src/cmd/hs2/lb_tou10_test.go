//go:build linux

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tou"
)

func tou10Pair() engine.TouPair {
	return engine.TouPair{K: "192.0.2.1", I: "192.0.2.2", UDP: "192.0.2.1:7000", KIn: "198.18.0.2", IIn: "198.18.0.3", On: true}
}

func tou10Dirs(t *testing.T) {
	d, c, s := t.TempDir(), configPath, touStatusDir
	configPath, touStatusDir = filepath.Join(d, "x.json"), d
	t.Cleanup(func() { configPath, touStatusDir = c, s; os.Remove(lbDrainPath(filepath.Join(d, "x.json"))) })
}

func tou10Status(t *testing.T, p engine.TouPair, state string, at time.Time) {
	b, _ := json.Marshal(tou.Status{Name: touTun(p), State: state, Usable: state == "up", MTUOK: true, UpdatedMs: at.UnixMilli()})
	f := filepath.Join(touStatusDir, touTun(p)+".json")
	if err := os.WriteFile(f+".tmp", b, 0o600); err != nil {
		t.Fatal(err)
	}
	os.Rename(f+".tmp", f)
}

// The listener's errors are written by the ticks and read by the status
// writer (run with -race).
func TestTouListenErrRace(t *testing.T) {
	tou10Dirs(t)
	p := tou10Pair()
	m := &touMgr{edge: true, logf: func(string, ...any) {}, lnErr: map[string]string{}, stat: map[string]*tou.Status{}, st: touState{Pairs: []engine.TouPair{p}}}
	ln, err := engine.ListenLink("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	set := engine.MergeListeners(ln)
	defer set.Close()
	lbRunMu.Lock()
	old := lbRun
	lbRun = &lbRuntime{ln: set.(engine.ListenerSet)}
	lbRunMu.Unlock()
	prev := touInner.Load()
	touInner.Store(&[]string{p.IIn})
	curTou.Store(m)
	defer func() { lbRunMu.Lock(); lbRun = old; lbRunMu.Unlock(); touInner.Store(prev); curTou.Store(nil) }()
	done := make(chan bool)
	go func() {
		for k := 0; k < 300; k++ {
			m.listenInner(fileConfig{Addr: "127.0.0.1:443"})
			m.mu.Lock()
			clear(m.lnErr)
			m.mu.Unlock()
		}
		close(done)
	}()
	for {
		select {
		case <-done:
			return
		default:
			touStatusNow()
		}
	}
}

// After a hand-over the old process's links over UDP are not in this one's
// count: their carrier must not be removed or rebuilt before the drain ends.
func TestTouOldProcessLinks(t *testing.T) {
	tou10Dirs(t)
	defer zduParentPid.Store(0)
	p := tou10Pair()
	for _, c := range []struct {
		name string
		port int // 0: udp-listen off
	}{{"via tcp", 0}, {"another port", 7001}} {
		lb, err := engine.NewLB([]engine.LBPath{{Local: p.K, Remote: p.I, Addr: p.I + ":443", Weight: 100, Primary: true}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		m := &touMgr{lb: lb, logf: t.Logf, started: time.Now(), run: map[string]*touRun{}, count: map[any]engine.LinkCount{}, lnErr: map[string]string{},
			stat: map[string]*tou.Status{}, st: touState{Pairs: []engine.TouPair{p}, Want: map[string]string{p.I: "udp"}}}
		m.conf, m.state = touFiles(configPath)
		cfg := fileConfig{Mode: "listen", Reverse: true, Addr: p.I + ":443", LB: &lbConfig{Enabled: true}}
		if c.port != 0 {
			cfg.LB.UDPListen = &lbUDPListen{Port: c.port}
		}
		now := time.Now()
		ticks := func(d time.Duration) bool { // the pair is still what it was
			for e := now.Add(d); now.Before(e); now = now.Add(5 * time.Second) {
				m.exitTick(context.Background(), cfg, now)
			}
			return len(m.st.Pairs) == 1 && m.st.Pairs[0].UDP == p.UDP
		}
		drain := func(udp int) {
			b, _ := json.Marshal(lbDrainFile{PID: os.Getppid(), Updated: now.Unix() + 50, Paths: []engine.LBPathView{{Local: p.K, Remote: p.I, Links: 9, UDP: udp}}})
			os.MkdirAll(filepath.Dir(lbDrainPath(configPath)), 0o755)
			if err := writeFileAtomicMode(lbDrainPath(configPath), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		os.Remove(lbDrainPath(configPath))
		zduParentPid.Store(int64(os.Getppid()))
		if !ticks(50 * time.Second) {
			t.Fatalf("%s: gone while the old process's count is not known", c.name)
		}
		drain(2)
		if !ticks(50 * time.Second) {
			t.Fatalf("%s: gone under the old process's links", c.name)
		}
		if (m.note != "") != (c.port != 0) {
			t.Fatalf("%s: note %q", c.name, m.note)
		}
		drain(0)
		if ticks(50 * time.Second) {
			t.Fatalf("%s: kept with no link left", c.name)
		}
		zduParentPid.Store(0)
	}
}

// A draining old Iran process still sees its carriers die and come back.
func TestTouDrainHealth(t *testing.T) {
	if os.Getenv("TOU10_CHILD") == "" {
		c := exec.Command(os.Args[0], "-test.run=^TestTouDrainHealth$", "-test.v")
		c.Env = append(os.Environ(), "TOU10_CHILD=1", "HS2_ZDU=1")
		if b, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, b)
		}
		return
	}
	tou10Dirs(t)
	p := tou10Pair()
	_, sf := touFiles(configPath)
	if err := writeIfChanged(sf, touState{Pairs: []engine.TouPair{p}}); err != nil {
		t.Fatal(err)
	}
	fc := touTestIran()
	fc.LB.Iran[0].Via = "udp"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tou10Status(t, p, "up", time.Now())
	m := startTou(ctx, fc, []byte("k"), nil, engine.NewLBAdvert(nil, nil, nil), t.Logf)
	see := func(dead bool, what string) {
		t.Helper()
		for k := 0; k < 30; k++ {
			tou10Status(t, p, map[bool]string{true: "down", false: "up"}[dead], time.Now())
			time.Sleep(100 * time.Millisecond)
			m.mu.Lock()
			read := len(m.stat) > 0
			m.mu.Unlock()
			if read && m.edgeDead(p.I+">"+p.K) == dead {
				return
			}
		}
		t.Fatal(what)
	}
	see(false, "never up")
	if !engine.ZDUEnterDrain() {
		t.Fatal("no drain")
	}
	time.Sleep(1200 * time.Millisecond)
	see(true, "the death is not seen in the drain")
	see(false, "the return is not seen in the drain")
}

// The wall clock is set forward or back: a live carrier stays, a dead one does
// not come to life.
func TestTouClockJump(t *testing.T) {
	tou10Dirs(t)
	p := tou10Pair()
	now := time.Now()
	for k, jump := range []time.Duration{0, time.Minute, -time.Hour, 0} {
		for j := 0; j < 3; j++ {
			now = now.Add(time.Second)
			tou10Status(t, p, "up", now.Add(jump-200*time.Millisecond))
			// the reader's wall clock before the jump is known to it
			if s := readCarrier(p, now); s == nil {
				t.Fatalf("jump %d (%v): a live carrier looks dead", k, jump)
			} else if s.Silent(now) {
				t.Fatalf("jump %d: silent", k)
			}
		}
	}
	tou10Status(t, p, "up", now.Add(time.Hour)) // then the clock goes back
	readCarrier(p, now)
	if readCarrier(p, now.Add(5*time.Second)) != nil {
		t.Fatal("a dead carrier looks alive")
	}
}

func TestTouExitBlockOwnPairs(t *testing.T) {
	m := &touMgr{st: touState{Pairs: []engine.TouPair{tou10Pair(), {K: "a", I: "b"}}}}
	b := m.exitBlock()
	m.st.Pairs[0], m.st.Pairs[1] = m.st.Pairs[1], m.st.Pairs[0] // save sorts in place
	if b.Pairs[0] != tou10Pair() {
		t.Fatal("the block shares the manager's array")
	}
	for mtu, ok := range map[int]bool{0: true, 1000: true, 1500: true, 999: false, 1501: false, -1: false} {
		p := tou10Pair()
		if p.MTU = mtu; (checkTouPair(p) == nil) != ok {
			t.Error(fmt.Sprint("mtu ", mtu))
		}
	}
}

// An auto path with two carriers: made only for an Iran side that knows it, on
// IPv4, with GRE allowed; one of them carries, and the other side sees which.
func TestAuto3Pairs(t *testing.T) {
	tou10Dirs(t)
	const k, i4, i6 = "192.0.2.1", "192.0.2.2", "2001:db8::2"
	lb, err := engine.NewLB([]engine.LBPath{{Local: k, Remote: i4, Addr: i4 + ":443", Weight: 50, Primary: true}, {Local: "2001:db8::1", Remote: i6, Addr: "[" + i6 + "]:443", Weight: 50}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	mk := func() *touMgr {
		m := &touMgr{lb: lb, logf: t.Logf, started: time.Now().Add(-time.Hour), run: map[string]*touRun{}, count: map[any]engine.LinkCount{}, lnErr: map[string]string{}, stat: map[string]*tou.Status{}}
		m.conf, m.state = touFiles(configPath)
		return m
	}
	m := mk()
	cfg := fileConfig{Mode: "listen", Reverse: true, Addr: i4 + ":443", LB: &lbConfig{Enabled: true, UDPListen: &lbUDPListen{Port: 7000}}}
	now := time.Now()
	ctx, stop := context.WithCancel(context.Background())
	stop() // no probe leaves the test
	tick := func(sec int) {
		for range sec {
			now = now.Add(time.Second)
			m.exitTick(ctx, cfg, now)
		}
	}
	want := map[string]string{i4: "auto", i6: "auto"}
	for _, c := range []struct {
		auto3, gre6, gre bool
		pairs            int
	}{{false, false, true, 2}, {true, true, false, 2}, {true, true, true, 4}, {true, false, true, 3}} {
		m = mk()
		m.exitGot(&engine.TouBlock{Want: want, Auto3: c.auto3, GRE6: c.gre6})
		cfg.LB.UDPListen.GRE = c.gre
		if tick(2); len(m.st.Pairs) != c.pairs {
			t.Fatalf("%+v: %+v", c, m.st.Pairs)
		}
		// an IPv6 GRE path is in its own file only: a running older carrier refuses a file with one
		for _, f := range []struct {
			file   string
			v4, v6 int
		}{{m.conf, 1, 1}, {touGREConf(m.conf), (c.pairs - 1) / 2, 0}, {touGRE6Conf(m.conf), 0, c.pairs / 4}} {
			b, _ := os.ReadFile(f.file)
			if v6 := strings.Count(string(b), `"remote": "[`); v6 != f.v6 || strings.Count(string(b), `"remote": "`)-v6 != f.v4 {
				t.Fatalf("%+v: %s: %s", c, f.file, b)
			}
		}
	}
	g := slices.IndexFunc(m.st.Pairs, func(p engine.TouPair) bool { return p.Alt })
	alt := m.st.Pairs[g]
	udp := m.st.Pairs[slices.IndexFunc(m.st.Pairs, func(p engine.TouPair) bool { return !p.Alt && p.I == i4 })]
	if alt.Proto != "gre" || alt.I != i4 || alt.KIn == udp.KIn || pairKey(alt) != k+">"+i4+"#gre" || pairKey(udp) != k+">"+i4 {
		t.Fatalf("%+v", alt)
	}
	// TCP dead, UDP shut, GRE open: GRE
	n := uint64(1000)
	feed := func(sec int, u, g string) {
		for range sec {
			tou10Status(t, udp, u, now.Add(time.Second))
			b, _ := json.Marshal(tou.Status{Name: touTun(alt), State: g, Usable: g == "up", MTUOK: true, UpdatedMs: now.Add(time.Second).UnixMilli(), SentN: n})
			os.WriteFile(filepath.Join(touStatusDir, touTun(alt)+".json"), b, 0o600)
			m.mu.Lock()
			m.peerLoss, m.peerSent = map[string]float64{pairKey(alt): 0}, map[string][2]uint64{pairKey(alt): {n, 0}}
			m.mu.Unlock()
			n += 4
			tick(1)
		}
	}
	feed(70, "down", "up")
	r := m.run[pairKey(udp)]
	for _, at := range []time.Duration{-20 * time.Second, -5 * time.Second} {
		m.mu.Lock()
		r.sw.Probed(now.Add(at), false)
		m.mu.Unlock()
	}
	feed(2, "down", "up")
	on := func() (w string) {
		for _, p := range m.st.Pairs {
			if p.On {
				w += protoWord(p.Proto)
			}
		}
		return
	}
	if on() != "GRE" || !m.exitLeft(k+">"+i4, false) || m.exitLeft(k+">"+i4, true) {
		t.Fatal(on())
	}
	if x, ok := m.useUDP(engine.LBPath{Local: k, Remote: i4}); !ok || !x.Alt {
		t.Fatalf("%+v", x)
	}
	// the state survives a restart
	if s := loadTouState(m.state); !s.Auto3 || !slices.ContainsFunc(s.Pairs, func(p engine.TouPair) bool { return p.Alt && p.On }) {
		t.Fatalf("%+v", s)
	}
	// Iran takes it, and tells its two carriers apart
	b := m.exitBlock()
	e := mk()
	e.edge = true
	e.fc = fileConfig{Mode: "dial", Reverse: true, LB: &lbConfig{Enabled: true, Iran: []lbIP{{IP: i4, Via: "auto"}, {IP: i6, Via: "auto"}}}}
	if x := e.edgeBlock(); !x.Auto3 || !x.GRE6 {
		t.Fatal("does not say it can")
	}
	e.fc.LB.Iran[0].Via, e.fc.LB.Iran[1].Via = "gre", "udp" // the last auto went: the GRE one beside is in use still
	if x := e.edgeBlock(); !x.Auto3 || !x.GRE6 {
		t.Fatal("no longer says it can")
	}
	e.fc.LB.Iran[0].Via, e.fc.LB.Iran[1].Via = "auto", "auto"
	e.edgeGot(b)
	if len(e.st.Pairs) != 3 {
		t.Fatalf("%+v", e.st.Pairs)
	}
	path := i4 + ">" + k
	e.stat = map[string]*tou.Status{pairKey(udp): {State: "down"}, pairKey(alt): {State: "up", Usable: true}}
	if u, known := e.edgeWant(path); !u || !known || !e.edgeLeft(path, false) || e.edgeLeft(path, true) || e.edgeDead(path) || !e.edgeDeadIn(path, false) || e.edgeDeadIn(path, true) {
		t.Fatal("Iran's view of the two carriers")
	}
	// auto to udp: GRE stays until UDP carries, then ends
	m.exitGot(&engine.TouBlock{Want: map[string]string{i4: "udp", i6: "auto"}, Auto3: true})
	if feed(3, "down", "up"); on() != "GRE" {
		t.Fatal("left GRE before UDP works: ", on())
	}
	if feed(35, "up", "up"); on() != "UDP" {
		t.Fatal(on())
	}
	if feed(40, "up", "up"); len(m.st.Pairs) != 2 {
		t.Fatalf("the spare carrier stays: %+v", m.st.Pairs)
	}
	// back to auto, then an older Iran: it is not told of the second carrier
	m.exitGot(&engine.TouBlock{Want: want, Auto3: true})
	feed(2, "up", "up")
	m.exitGot(&engine.TouBlock{Want: want})
	if x := m.exitBlock(); len(m.st.Pairs) != 3 || len(x.Pairs) != 2 || slices.ContainsFunc(x.Pairs, func(p engine.TouPair) bool { return p.Alt }) {
		t.Fatalf("%+v", x)
	}
	if feed(40, "up", "up"); len(m.st.Pairs) != 2 {
		t.Fatal("stays")
	}
	// gre to auto: the same carrier goes on, and UDP comes beside it
	m = mk()
	m.st.Pairs, m.state = nil, m.state+"2"
	m.exitGot(&engine.TouBlock{Want: map[string]string{i4: "gre"}, Auto3: true})
	tick(1)
	alt = m.st.Pairs[0]
	alt.Alt = false
	feed(5, "up", "up")
	if on() != "GRE" || len(m.st.Pairs) != 1 {
		t.Fatalf("%+v", m.st.Pairs)
	}
	m.exitGot(&engine.TouBlock{Want: map[string]string{i4: "auto"}, Auto3: true})
	if feed(3, "up", "up"); on() != "GRE" || len(m.st.Pairs) != 2 || !slices.ContainsFunc(m.st.Pairs, func(p engine.TouPair) bool { return p.Alt && p.KIn == alt.KIn && p.On }) {
		t.Fatalf("%+v", m.st.Pairs)
	}
	for _, c := range []struct {
		s    touPairStatus
		want []string
	}{{touPairStatus{Path: "a > b", UDP: "k", Proto: "gre", State: "up", On: true, Now: "GRE", Why: "TCP does not get through, GRE 0.0%", At: 1}, []string{"GRE a > b", "new links: GRE since", "TCP does not get through"}},
		{touPairStatus{Path: "a > b", UDP: "k:7000", State: "down", Now: "GRE", Why: "TCP does not get through, GRE 0.0%", At: 1}, []string{"UDP a > b", "closed", "new links: GRE since"}}} {
		for _, w := range c.want {
			if l := touLines(lbStatus{Tou: []touPairStatus{c.s}})[0]; !strings.Contains(l, w) {
				t.Errorf("%q not in %q", w, l)
			}
		}
	}
}
