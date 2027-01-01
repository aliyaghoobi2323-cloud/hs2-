package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tou"
)

type swapLab struct {
	t    *testing.T
	m    *touMgr
	cfg  fileConfig
	now  time.Time
	want map[string]string
	peer int
	bad  map[string]bool // outer addresses that do not get through
	logs []string
}

func newSwapLab(t *testing.T, ks, is []string, u lbUDPListen, via string) *swapLab {
	t.Helper()
	tou10Dirs(t)
	var ps []engine.LBPath
	for _, k := range ks {
		for _, i := range is {
			ps = append(ps, engine.LBPath{Local: k, Remote: i, Addr: i + ":443", Weight: 1, Primary: len(ps) == 0})
		}
	}
	lb, err := engine.NewLB(ps, nil)
	if err != nil {
		t.Fatal(err)
	}
	l := &swapLab{t: t, now: time.Now(), want: map[string]string{}, peer: touPairsMax, bad: map[string]bool{},
		cfg: fileConfig{Mode: "listen", Reverse: true, Addr: is[0] + ":443", LB: &lbConfig{Enabled: true, UDPListen: &u}}}
	for _, i := range is {
		l.want[i] = via
	}
	l.m = &touMgr{lb: lb, logf: func(f string, a ...any) { l.logs = append(l.logs, fmt.Sprintf(f, a...)) }, started: l.now.Add(-time.Hour), run: map[string]*touRun{},
		count: map[any]engine.LinkCount{}, lnErr: map[string]string{}, stat: map[string]*tou.Status{}}
	l.m.conf, l.m.state = touFiles(configPath)
	return l
}

func (l *swapLab) run(sec int) {
	l.t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	stop()
	l.m.exitGot(&engine.TouBlock{Want: l.want, Auto3: true, MaxPairs: l.peer})
	for range sec {
		l.now = l.now.Add(time.Second)
		for _, p := range l.m.allLocked() {
			s := "up"
			if l.bad[outerHost(p)] {
				s = "connecting"
			}
			tou10Status(l.t, p, s, l.now)
		}
		l.m.exitTick(ctx, l.cfg, l.now)
	}
}

func outerHost(p engine.TouPair) string { return p.UDP[:strings.LastIndex(p.UDP, ":")] }

func (l *swapLab) outs() (main, spare string) {
	f := func(ps []engine.TouPair) string {
		var o []string
		for _, p := range ps {
			o = append(o, outerHost(p)+p.Spare)
		}
		slices.Sort(o)
		return strings.Join(slices.Compact(o), ",")
	}
	return f(l.m.st.Pairs), f(l.m.st.Spare)
}

const k1, k2 = "192.0.2.1", "192.0.2.9"

// Production's config as it is: ip of one Kharej address, two registered.
func TestSwapOuterAddress(t *testing.T) {
	for _, via := range []string{"gre", "udp"} {
		l := newSwapLab(t, []string{k1, k2}, []string{"192.0.2.2", "192.0.2.3"}, lbUDPListen{Port: 7000, IP: k1, GRE: true}, via)
		l.peer = 0 // the older Iran side: as before
		l.run(40)
		if a, b := l.outs(); len(l.m.st.Pairs) != 4 || a != k1 || b != "" {
			t.Fatal(via, a, b)
		}
		file := l.m.conf
		if via == "gre" {
			file = touGREConf(file)
		}
		before := swapPaths(t, file)
		l.peer = touPairsMax
		l.bad[k2] = true
		l.run(60)
		if a, b := l.outs(); a != k1 || b != k2+"new" || len(l.m.st.Spare) != 2 {
			t.Fatal(via, "left a working carrier for one that does not work: ", a, b)
		}
		for n, p := range before { // the running carriers' entries stay byte for byte: their service does not touch them
			if swapPaths(t, file)[n] != p {
				t.Fatal("changed ", n)
			}
		}
		b := l.m.exitBlockAll()
		if len(b.Pairs) != 4 || len(b.Spare) != 2 || b.MaxPairs != touPairsMax {
			t.Fatalf("%+v", b)
		}
		l.bad[k2] = false
		on := map[string]bool{}
		for _, p := range l.m.st.Pairs {
			on[pairKey(p)] = p.On
		}
		l.run(8)
		if a, b := l.outs(); a != k1+","+k2 || b != k1+"old" {
			t.Fatal(via, a, b, l.logs)
		}
		for _, p := range l.m.st.Pairs {
			if outerHost(p) != p.K || p.On != on[pairKey(p)] {
				t.Fatalf("%+v", p)
			}
		}
		if s := loadTouState(l.m.state); len(s.Spare) != 2 || s.PeerPairs != touPairsMax {
			t.Fatalf("%+v", s)
		}
		l.run(35)
		if a, b := l.outs(); a != k1+","+k2 || b != "" {
			t.Fatal(via, "the former carrier stays: ", a, b)
		}
		l.peer = 0 // Iran went back to the older hs2: what works is left alone
		l.run(40)
		if a, b := l.outs(); a != k1+","+k2 || b != "" {
			t.Fatal(via, a, b)
		}
		l.peer, l.cfg.LB.UDPListen.Fixed = touPairsMax, true
		l.run(45)
		if a, b := l.outs(); a != k1 || b != "" {
			t.Fatal(via, "fixed: ", a, b)
		}
	}
}

func swapPaths(t *testing.T, file string) map[string]string {
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var c tou.Config
	json.Unmarshal(b, &c)
	out := map[string]string{}
	for _, p := range c.Paths {
		x, _ := json.Marshal(p)
		out[p.Name] = string(x)
	}
	return out
}

// Iran takes the spares, tells their links apart and keeps both services' files whole.
func TestSwapEdge(t *testing.T) {
	l := newSwapLab(t, []string{k1, k2}, []string{"192.0.2.2"}, lbUDPListen{Port: 7000, IP: k1, GRE: true}, "gre")
	l.peer = 0
	l.run(40)
	l.peer = touPairsMax
	l.run(8)
	b := l.m.exitBlockAll()
	e := &touMgr{edge: true, logf: t.Logf, run: map[string]*touRun{}, lnErr: map[string]string{}, stat: map[string]*tou.Status{},
		fc: fileConfig{Mode: "dial", Reverse: true, Addr: "192.0.2.2:443", LB: &lbConfig{Enabled: true, Iran: []lbIP{{IP: "192.0.2.2", Via: "gre"}}}}}
	e.conf = filepath.Join(t.TempDir(), "e.json")
	e.state = e.conf + ".state"
	e.edgeGot(b)
	if len(e.st.Pairs) != 2 || len(e.st.Spare) != 1 || len(*touInner.Load()) != 3 {
		t.Fatalf("%+v", e.st)
	}
	os.WriteFile(configPath, []byte(`{"shared_key":"`+touTestKey+`"}`), 0o600)
	if c, _, err := tou.LoadConfig(touGREConf(e.conf)); err != nil || len(c.Paths) != 3 {
		t.Fatal(err)
	}
	old := e.st.Spare[0]
	path := old.I + ">" + old.K
	for _, p := range e.st.Pairs {
		e.stat[pairKey(p)] = &tou.Status{State: "up", Usable: true}
	}
	e.stat[pairKey(old)] = &tou.Status{State: "down", TxLossPct: 7}
	if dead, left, ok := e.spareLink(old.IIn); !dead || !left || !ok || e.edgeDead(path) {
		t.Fatal(dead, left, ok)
	}
	if _, _, ok := e.spareLink(e.st.Pairs[0].IIn); ok {
		t.Fatal("the path's carrier taken for a spare one")
	}
	if x := e.edgeBlock(); x.MaxPairs != touPairsMax || x.Loss[pairKey(old)] != 7 {
		t.Fatalf("%+v", x)
	}
	// an hs2 before this: the same block without what it does not know
	b.MaxPairs, b.Spare = 0, nil
	if e.edgeGot(b); len(e.st.Pairs) != 2 || len(e.st.Spare) != 0 || e.st.PeerPairs != 0 {
		t.Fatalf("%+v", e.st)
	}
}

// 4 x 32 pairs; an older Iran side gets 32; one more than there can be is said.
func TestSwapManyPairs(t *testing.T) {
	var ks, is []string
	for i := range 5 {
		ks = append(ks, fmt.Sprintf("203.0.113.%d", i+1))
	}
	for i := range 27 {
		is = append(is, fmt.Sprintf("198.51.100.%d", i+1))
	}
	l := newSwapLab(t, ks, is, lbUDPListen{Port: 7000, GRE: true}, "auto")
	l.run(2)
	if n, a := pairCount(l.m.st.Pairs, false), pairCount(l.m.st.Pairs, true); n != touPairsMax || a != touPairsMax || !strings.HasPrefix(l.m.note, "14 path(s)") {
		t.Fatal(n, a, l.m.note)
	}
	if n := strings.Count(strings.Join(l.logs, "\n"), "have no carrier"); n != 1 {
		t.Fatal(n, " times said")
	}
	l.peer = 0
	l.run(1)
	b := l.m.exitBlockAll()
	if pairCount(b.Pairs, false) != 32 || pairCount(b.Pairs, true) != 32 {
		t.Fatal(len(b.Pairs))
	}
	os.WriteFile(configPath, []byte(`{"shared_key":"`+touTestKey+`"}`), 0o600)
	for f, n := range map[string]int{l.m.conf: 128, touGREConf(l.m.conf): 128} {
		if c, _, err := tou.LoadConfig(f); err != nil || len(c.Paths) != n {
			t.Fatal(err)
		}
	}
}

func TestUDPListenOwn(t *testing.T) {
	cur, _ := json.Marshal(map[string]any{"mode": "listen", "reverse": true, "carrier": "l3mtcp", "addr": "192.0.2.2:443", "bind_local_ip": k1, "shared_key": touTestKey,
		"lb": map[string]any{"enabled": true, "iran": []map[string]any{{"ip": "192.0.2.2", "weight": 100}}, "udp_listen": map[string]any{"port": 2083, "ip": k1, "gre": true}}})
	run := func(cur []byte, ip string) ([]byte, lbUDPListen) {
		t.Helper()
		var fc fileConfig
		if err := json.Unmarshal(cur, &fc); err != nil {
			t.Fatal(err)
		}
		fs := flag.NewFlagSet("x", flag.ContinueOnError)
		nb, err := udpListenChange(cur, fc, ip, nil, nil, touFlags(fs))
		if err != nil {
			t.Fatal(err)
		}
		var out fileConfig
		json.Unmarshal(nb, &out)
		return nb, *out.LB.UDPListen
	}
	if _, u := run(cur, ""); !reflect.DeepEqual(u, lbUDPListen{Port: 2083, IP: k1, GRE: true}) {
		t.Fatalf("%+v", u)
	}
	nb, u := run(cur, "127.0.0.1")
	if !u.Fixed || u.IP != "127.0.0.1" {
		t.Fatalf("%+v", u)
	}
	if _, u = run(nb, "own"); !reflect.DeepEqual(u, lbUDPListen{Port: 2083, GRE: true}) {
		t.Fatalf("%+v", u)
	}
}

// Iran learns which paths a reload removed, and retires their links.
func TestSwapGone(t *testing.T) {
	l := newSwapLab(t, []string{k1, k2}, []string{"192.0.2.2"}, lbUDPListen{Port: 7000, GRE: true}, "gre")
	l.run(2)
	l.m.setGone([]string{"192.0.2.2>" + k2})
	b := l.m.exitBlockAll()
	e := &touMgr{edge: true, logf: t.Logf, run: map[string]*touRun{}, lnErr: map[string]string{}, stat: map[string]*tou.Status{},
		fc: fileConfig{Mode: "dial", Reverse: true, Addr: "192.0.2.2:443", LB: &lbConfig{Enabled: true, Iran: []lbIP{{IP: "192.0.2.2", Via: "gre"}}}}}
	e.conf = filepath.Join(t.TempDir(), "e.json")
	e.state = e.conf + ".state"
	if e.pathGone("192.0.2.2>" + k2) {
		t.Fatal("before any word")
	}
	if e.edgeGot(b); !e.pathGone("192.0.2.2>"+k2) || e.pathGone("192.0.2.2>"+k1) {
		t.Fatal(b.Gone)
	}
	if e.edgeGot(nil); e.pathGone("192.0.2.2>" + k2) {
		t.Fatal("kept after an older Kharej came")
	}
}

// A removed path's carrier says why it is still there.
func TestGoneText(t *testing.T) {
	r := touPairStatus{Path: k2 + " > 192.0.2.2", Proto: "gre", State: "up", Gone: true, Links: 2, Users: 7}
	if l := touLines(lbStatus{Tou: []touPairStatus{r}})[0]; !strings.Contains(l, "takes no new user, ends with its 2 link(s); 7 user stream(s)") || strings.Contains(l, "new links:") {
		t.Fatal(l)
	}
}

// The balancer forgets a removed path with its last link; its carrier, there
// for a while more, is still not one that new links use.
func TestGoneAfterLastLink(t *testing.T) {
	l := newSwapLab(t, []string{k1, k2}, []string{"192.0.2.2"}, lbUDPListen{Port: 7000, GRE: true}, "gre")
	l.run(2)
	lb, err := engine.NewLB([]engine.LBPath{{Local: k1, Remote: "192.0.2.2", Addr: "192.0.2.2:443", Weight: 1, Primary: true}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	l.m.lb = lb
	l.run(1)
	if !l.m.pathGone("192.0.2.2>"+k2) || l.m.pathGone("192.0.2.2>"+k1) {
		t.Fatal(*l.m.gone.Load())
	}
	if l.run(60); len(l.m.st.Pairs) != 1 {
		t.Fatal("its carrier stays", l.m.st.Pairs)
	}
}
