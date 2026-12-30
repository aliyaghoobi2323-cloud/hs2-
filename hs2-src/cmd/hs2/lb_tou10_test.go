//go:build linux

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
