package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tou"
)

// besideLab: one path whose carriers hold links (the drain file of an old
// process says how many), each carrier with a state of its own.
type besideLab struct {
	*swapLab
	state map[string]string // protoWord -> carrier state
	links int
}

func newBesideLab(t *testing.T, via string) *besideLab {
	l := &besideLab{newSwapLab(t, []string{k1}, []string{"192.0.2.2"}, lbUDPListen{Port: 7000, GRE: true}, via), map[string]string{"UDP": "up", "GRE": "up"}, 0}
	t.Cleanup(func() { zduParentPid.Store(0) })
	return l
}

func (l *besideLab) run(sec int) {
	l.t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	stop()
	zduParentPid.Store(int64(os.Getppid()))
	l.m.exitGot(&engine.TouBlock{Want: l.want, Auto3: true, MaxPairs: l.peer})
	for range sec {
		l.now = l.now.Add(time.Second)
		b, _ := json.Marshal(lbDrainFile{PID: os.Getppid(), Updated: l.now.Unix(), Paths: []engine.LBPathView{{Local: k1, Remote: "192.0.2.2", Links: l.links, UDP: l.links}}})
		os.MkdirAll(filepath.Dir(lbDrainPath(configPath)), 0o755)
		if err := writeFileAtomicMode(lbDrainPath(configPath), b, 0o600); err != nil {
			l.t.Fatal(err)
		}
		for _, p := range l.m.allLocked() {
			tou10Status(l.t, p, l.state[protoWord(p.Proto)], l.now)
		}
		l.m.exitTick(ctx, l.cfg, l.now)
	}
}

// has: the carriers there are, and what new links go over.
func (l *besideLab) has() (s, on string) {
	for _, p := range l.m.st.Pairs {
		s += protoWord(p.Proto)
	}
	return s, pathWord(l.m.st.Pairs, l.m.st.Pairs[0])
}

func (l *besideLab) check(at, has, on string) {
	l.t.Helper()
	if h, o := l.has(); h != has || o != on {
		l.t.Fatalf("%s: carriers %s, new links %s; want %s, %s\n%s", at, h, o, has, on, strings.Join(l.logs, "\n"))
	}
}

// udp to gre with users on the UDP links: the GRE carrier comes up at once
// beside it, new links stay on UDP until it is open, and it goes on as the
// path's only one after the last UDP link.
func TestL81UDPToGRE(t *testing.T) {
	l := newBesideLab(t, "udp")
	l.links = 4
	l.run(6)
	l.check("udp", "UDP", "UDP")
	l.want["192.0.2.2"], l.state["GRE"] = "gre", "connecting"
	l.run(1)
	l.check("gre asked for", "UDPGRE", "UDP")
	l.run(60)
	l.check("gre does not open", "UDPGRE", "UDP")
	l.state["GRE"] = "up"
	n := 0
	for ; n < 40; n++ {
		if _, on := l.has(); on == "GRE" {
			break
		}
		l.run(1)
	}
	t.Logf("new links on GRE %d s after it opened", n)
	if n > 5 {
		t.Fatal("slow")
	}
	if p := lastPair(l.m.st.Pairs, l.m.st.Pairs[0]); p.Why != "set to gre" {
		t.Fatal(p.Why)
	}
	l.run(60)
	l.check("the UDP links' users go on", "UDPGRE", "GRE")
	gre := l.m.st.Pairs[1].KIn
	l.links = 0
	l.run(1)
	l.check("the last UDP link ended", "GRE", "GRE")
	if p := l.m.st.Pairs[0]; p.Alt || p.KIn != gre {
		t.Fatalf("another carrier: %+v", p)
	}
	l.run(60)
	l.check("later", "GRE", "GRE")
}

// UDP dies while GRE is not open: TCP, as ever.
func TestL81UDPDiesMeanwhile(t *testing.T) {
	l := newBesideLab(t, "udp")
	l.links = 4
	l.run(6)
	l.want["192.0.2.2"], l.state["GRE"] = "gre", "connecting"
	l.run(3)
	l.state["UDP"] = "down"
	l.run(3)
	if _, on := l.has(); on != "TCP" {
		t.Fatal(on)
	}
	l.state["GRE"] = "up"
	l.run(6)
	l.check("gre opened", "GRE", "GRE")
}

// gre to udp is the same the other way.
func TestL81GREToUDP(t *testing.T) {
	l := newBesideLab(t, "gre")
	l.links = 4
	l.run(6)
	l.check("gre", "GRE", "GRE")
	gre := l.m.st.Pairs[0].KIn
	l.want["192.0.2.2"], l.state["UDP"] = "udp", "connecting"
	l.run(20)
	l.check("udp does not open", "UDPGRE", "GRE")
	if l.m.st.Pairs[1].KIn != gre {
		t.Fatal("the GRE carrier in use was made anew")
	}
	l.state["UDP"] = "up"
	l.run(6)
	l.check("udp opened", "UDPGRE", "UDP")
	l.links = 0
	l.run(40)
	l.check("the GRE links ended", "UDP", "UDP")
}

// An Iran side that knows one carrier a path, and the switch off: as before.
func TestL81BesideOff(t *testing.T) {
	defer func(o bool) { besideOn = o }(besideOn)
	besideOn = false
	l := newBesideLab(t, "udp")
	l.links = 4
	l.run(6)
	l.want["192.0.2.2"] = "gre"
	l.run(40)
	l.check("off", "UDP", "TCP")
	l.links = 0
	l.run(5)
	l.check("no links left", "GRE", "GRE")
}

// Iran has a text for an auto path before Kharej said anything of it.
func TestL81DirText(t *testing.T) {
	defer curKeeper.Store(nil)
	m := &touMgr{edge: true, lnErr: map[string]string{}, stat: map[string]*tou.Status{}}
	cfg := fileConfig{Mode: "dial", Reverse: true, LB: &lbConfig{Enabled: true, Iran: []lbIP{{IP: "192.0.2.2", Dir: "auto"}, {IP: "192.0.2.3"}}}}
	curKeeper.Store(&engine.DirectKeeper{})
	d := m.dirsNow(cfg)
	if len(d) != 1 || !strings.Contains(d["192.0.2.2>kharej"], "no domain is set here") {
		t.Fatal(d)
	}
	cfg.LB.Iran[0].DirectHost = "k.example.com"
	if d = m.dirsNow(cfg); len(d) != 1 || !strings.Contains(d["192.0.2.2>kharej"], "takes no connection from here yet") {
		t.Fatal(d)
	}
	m.dirs = map[string]string{"192.0.2.2>192.0.2.1": "x"}
	if d := m.dirsNow(cfg); len(d) != 1 || d["192.0.2.2>192.0.2.1"] != "x" {
		t.Fatal(d)
	}
}

// The status is read under the reload lock: the text of an auto path must not
// ask for it again.
func TestL81DirStatusNoLock(t *testing.T) {
	cfg := fileConfig{Mode: "dial", Reverse: true, LB: &lbConfig{Enabled: true, Iran: []lbIP{{IP: "192.0.2.2", Dir: "auto"}}}}
	lbRunMu.Lock()
	old := lbRun
	lbRun = &lbRuntime{fc: cfg}
	lbRunMu.Unlock()
	oldTou, oldKeep := curTou.Load(), curKeeper.Load()
	t.Cleanup(func() {
		lbRunMu.Lock()
		lbRun = old
		lbRunMu.Unlock()
		curTou.Store(oldTou)
		curKeeper.Store(oldKeep)
	})
	curTou.Store(&touMgr{edge: true, lnErr: map[string]string{}, stat: map[string]*tou.Status{}})
	curKeeper.Store(&engine.DirectKeeper{})
	got := make(chan lbStatus, 1)
	go func() { got <- lbStatusNow() }()
	select {
	case s := <-got:
		if len(s.Dirs) != 1 {
			t.Fatal(s.Dirs)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the status waits for its own lock")
	}
}
