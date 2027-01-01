package main

import (
	"encoding/json"
	"flag"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tou"
)

const touTestKey = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

func touTestIran() fileConfig {
	return fileConfig{Mode: "dial", Reverse: true, Carrier: "l3mtcp", Addr: "192.0.2.2:443", SharedKey: touTestKey,
		LB: &lbConfig{Enabled: true, Iran: []lbIP{{IP: "192.0.2.2", Weight: 50}, {IP: "192.0.2.3", Weight: 50}}}}
}

func TestViaValidate(t *testing.T) {
	ir := touTestIran()
	kh := fileConfig{Mode: "listen", Reverse: true, Carrier: "l3mtcp", Addr: "192.0.2.2:443", BindLocalIP: "192.0.2.1",
		LB: &lbConfig{Enabled: true, Iran: ir.LB.Iran, Kharej: []lbIP{{IP: "192.0.2.1", Weight: 100}}}}
	try := func(fc fileConfig, edit func(*lbConfig), ok bool, what string) {
		t.Helper()
		lb := *fc.LB
		lb.Iran = append([]lbIP(nil), lb.Iran...)
		lb.Kharej = append([]lbIP(nil), lb.Kharej...)
		edit(&lb)
		fc.LB = &lb
		if err := validateLB(fc); (err == nil) != ok {
			t.Errorf("%s: %v", what, err)
		}
	}
	for _, v := range []string{"", "tcp", "udp", "auto", "gre"} {
		try(ir, func(l *lbConfig) { l.Iran[1].Via = v }, true, "via "+v)
	}
	try(ir, func(l *lbConfig) { l.Iran[1].Via = "quic" }, false, "unknown via")
	try(ir, func(l *lbConfig) { l.Iran[1] = lbIP{IP: "2001:db8::2", Weight: 50, Via: "gre"} }, true, "gre on IPv6")
	try(ir, func(l *lbConfig) { l.Iran[1] = lbIP{IP: "auto6", Weight: 50, Via: "gre"} }, true, "gre on auto6")
	try(kh, func(l *lbConfig) { l.UDPListen = &lbUDPListen{Port: 7000, GRE: true} }, true, "gre listen")
	try(ir, func(l *lbConfig) { l.UDPAuto = &tou.AutoConf{LossPct: 99} }, false, "limit")
	try(ir, func(l *lbConfig) { l.UDPListen = &lbUDPListen{Port: 1} }, false, "listen on Iran")
	try(kh, func(l *lbConfig) { l.UDPListen = &lbUDPListen{Port: 7000, IP: "192.0.2.5"} }, true, "listen")
	try(kh, func(l *lbConfig) { l.UDPListen = &lbUDPListen{Port: 7000, IP: "2001:db8::1"} }, false, "family")
	try(kh, func(l *lbConfig) { l.UDPListen = &lbUDPListen{} }, false, "no port")
	try(kh, func(l *lbConfig) { l.Kharej[0].Via = "udp" }, false, "via on Kharej")
	d := ir
	d.Reverse = false
	try(d, func(l *lbConfig) { l.Iran[1].Via = "udp" }, false, "via in a direct tunnel")
}

func TestViaCommand(t *testing.T) {
	cur, _ := json.Marshal(map[string]any{"mode": "dial", "reverse": true, "carrier": "l3mtcp", "addr": "192.0.2.2:443", "shared_key": touTestKey,
		"lb": map[string]any{"enabled": true, "iran": []map[string]any{{"ip": "192.0.2.2", "weight": 50, "dir": "auto", "direct_host": "k.example.com"}, {"ip": "192.0.2.3", "weight": 50}}}})
	run := func(cur []byte, ip, via string, args ...string) fileConfig {
		t.Helper()
		var fc fileConfig
		if err := json.Unmarshal(cur, &fc); err != nil {
			t.Fatal(err)
		}
		fs := flag.NewFlagSet("x", flag.ContinueOnError)
		tf := touFlags(fs)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		nb, err := viaChange(cur, fc, ip, []string{via}, tf)
		if err != nil {
			t.Fatal(err)
		}
		var out fileConfig
		if err := json.Unmarshal(nb, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	a := run(cur, "192.0.2.2", "auto", "--loss", "8", "--hold", "120")
	if e := a.LB.Iran[0]; e.Via != "auto" || e.Dir != "auto" || e.DirectHost == "" || a.LB.Iran[1].Via != "" {
		t.Fatalf("%+v", a.LB.Iran)
	}
	if a.LB.UDPAuto == nil || a.LB.UDPAuto.LossPct != 8 || a.LB.UDPAuto.HoldS != 120 {
		t.Fatalf("%+v", a.LB.UDPAuto)
	}
	if b := run(cur, "192.0.2.2", "tcp"); b.LB.Iran[0].Via != "" || b.LB.UDPAuto != nil {
		t.Fatal("tcp must leave no trace")
	}
	if _, err := setViaIP(a.LB.Iran, "192.0.2.77", "udp"); err == nil {
		t.Fatal("unknown address taken")
	}
}

// Both sides' generated files fit each other and pass the carrier's checks.
func TestTouFilesBothSides(t *testing.T) {
	dir := t.TempDir()
	old := configPath
	defer func() { configPath = old }()
	configPath = filepath.Join(dir, "hs2.json")
	os.WriteFile(configPath, []byte(`{"shared_key":"`+touTestKey+`"}`), 0o600)
	kh := &touMgr{key: []byte("k")}
	used := map[string]bool{}
	var ps []engine.TouPair
	for _, i := range []string{"192.0.2.2", "192.0.2.3", "192.0.2.4"} { // one Kharej ip:port for all
		p := engine.TouPair{K: "192.0.2.1", I: i, UDP: "192.0.2.1:7000"}
		p.KIn, p.IIn = kh.newInner(p.K, p.I, used)
		a, b := kh.newInner(p.K, p.I, used)
		if a != p.KIn || b != p.IIn {
			t.Fatal("inner pair not stable")
		}
		used[p.KIn], used[p.IIn] = true, true
		if c, _ := kh.newInner(p.K, p.I, used); c == p.KIn {
			t.Fatal("a taken pair given again")
		}
		if err := checkTouPair(p); err != nil {
			t.Fatal(err)
		}
		ps = append(ps, p)
	}
	for _, edge := range []bool{false, true} {
		m := &touMgr{edge: edge}
		f := filepath.Join(dir, "tou", "x.json")
		if err := writeIfChanged(f, m.carrierConf(ps, 443)); err != nil {
			t.Fatal(err)
		}
		c, key, err := tou.LoadConfig(f)
		if err != nil || len(c.Paths) != 3 || len(key) != 32 {
			t.Fatal(edge, err)
		}
		if b, _ := os.ReadFile(f); strings.Contains(string(b), touTestKey) {
			t.Fatal("the key is in the carrier's file")
		}
		for i, p := range c.Paths {
			if p.Initiate != edge || p.Serve != edge || !tou.AutoInner.Contains(netip.MustParseAddr(p.InnerLocal)) || p.Tun != touTun(ps[i]) {
				t.Fatalf("%+v", p)
			}
		}
	}
	bad := ps[0]
	for _, edit := range []func(*engine.TouPair){func(p *engine.TouPair) { p.KIn = "10.0.0.1" }, func(p *engine.TouPair) { p.IIn = p.KIn },
		func(p *engine.TouPair) { p.UDP = "192.0.2.1:0" }, func(p *engine.TouPair) { p.I = "2001:db8::1" }, func(p *engine.TouPair) { p.UDP = "" }} {
		p := bad
		edit(&p)
		if checkTouPair(p) == nil {
			t.Errorf("accepted %+v", p)
		}
	}
}

func TestViaText(t *testing.T) {
	for _, c := range []struct {
		p    engine.LBPathView
		want string
	}{{engine.LBPathView{Links: 4}, "-"}, {engine.LBPathView{Via: "tcp", Links: 4}, "TCP"}, {engine.LBPathView{Via: "udp", Links: 4, UDP: 4}, "UDP"},
		{engine.LBPathView{Via: "udp", Links: 4}, "UDP (TCP)"}, {engine.LBPathView{Via: "gre", Links: 4, UDP: 4}, "GRE"}, {engine.LBPathView{Via: "gre", Links: 4}, "GRE (TCP)"}, {engine.LBPathView{Via: "gre", Links: 4, UDP: 3}, "GRE (GRE 3/4)"}, {engine.LBPathView{Via: "auto", Links: 4, UDP: 1}, "auto (UDP 1/4)"}, {engine.LBPathView{Via: "auto", Links: 4}, "auto (TCP)"}, {engine.LBPathView{Via: "auto", Links: 4, UDP: 4}, "auto (UDP)"}, {engine.LBPathView{Via: "auto", Links: 4, UDP: 4, GRE: 4}, "auto (GRE)"},
		{engine.LBPathView{Via: "auto", Links: 4, UDP: 3, GRE: 2}, "auto (UDP+GRE 3/4)"}} {
		if got := lbViaText(c.p); got != c.want {
			t.Errorf("%+v: %q, want %q", c.p, got, c.want)
		}
	}
}

func TestTouWanted(t *testing.T) {
	ir, kh := touTestIran(), touTestIran()
	kh.Mode = "listen"
	for _, c := range []struct {
		fc   fileConfig
		edit func(*lbConfig)
		want bool
	}{{ir, func(*lbConfig) {}, false}, {ir, func(l *lbConfig) { l.Iran[0].Via = "tcp" }, false}, {ir, func(l *lbConfig) { l.Iran[0].Via = "auto" }, true},
		{ir, func(l *lbConfig) { l.Iran[0] = lbIP{IP: "auto6", Via: "udp"} }, true}, {ir, func(l *lbConfig) { l.Iran[0].Via, l.Enabled = "udp", false }, false},
		{kh, func(l *lbConfig) { l.Iran[0].Via = "udp" }, false}, {kh, func(l *lbConfig) { l.UDPListen = &lbUDPListen{Port: 1} }, true}} {
		lb := *c.fc.LB
		lb.Iran = append([]lbIP(nil), lb.Iran...)
		c.edit(&lb)
		c.fc.LB = &lb
		b, _ := json.Marshal(c.fc)
		if got := touKinds[0].wanted(b); got != c.want {
			t.Errorf("%s: %v", b, got)
		}
	}
}

// A code made on one server carries no setting of that side to the other, and
// a via or udp-listen change asks for no code at all.
func TestTouSideSettings(t *testing.T) {
	ir := touTestIran().LB
	ir.Iran[1].Via, ir.Iran[1].Dir, ir.Iran[1].DirectHost, ir.UDPAuto = "auto", "direct", "k.example.com", &tou.AutoConf{LossPct: 8}
	kh := touTestIran().LB
	kh.UDPListen, kh.Direct = &lbUDPListen{Port: 7000}, &lbDirectListen{Port: 8444}
	a := sideLB(ir, kh, true) // Kharej's code on Iran
	if a.UDPListen != nil || a.Direct != nil || a.Iran[1].Via != "auto" || a.Iran[1].Dir != "direct" || a.UDPAuto == nil {
		t.Fatalf("%+v", a)
	}
	b := sideLB(kh, ir, false) // Iran's code on Kharej
	if b.UDPListen == nil || b.Direct == nil || b.UDPAuto != nil || b.Iran[1].Via+b.Iran[1].Dir+b.Iran[1].DirectHost != "" {
		t.Fatalf("%+v", b)
	}
	if ir.Iran[1].Via != "auto" || kh.UDPListen == nil {
		t.Fatal("the source was changed")
	}
	if c := sideLB(nil, kh, true); c.UDPListen != nil {
		t.Fatal("a new tunnel took the other side's port")
	}
	for p, want := range map[string]bool{"lb.udp_listen.port": false, "lb.udp_auto.loss_pct": false, "lb.iran.1.via": false, "lb.iran.1.dir": false,
		"lb.iran.1.ip": true, "lb.iran.1.weight": true, "lb.mode": true} {
		if isBilateral(p) != want {
			t.Errorf("%s: %v", p, !want)
		}
	}
}

// A disk that hangs in save must not hold the questions the link code asks
// under the LinkManager's lock; the last state still ends up in the file.
func TestTouSaveOffLock(t *testing.T) {
	m := &touMgr{state: filepath.Join(t.TempDir(), "tou", "s.json"), logf: t.Logf, stat: map[string]*tou.Status{},
		st: touState{Want: map[string]string{"192.0.2.2": "udp"}, Auto: &tou.AutoConf{LossPct: 5}}}
	m.conf = m.state + ".conf"
	in, out := make(chan bool, 8), make(chan bool)
	touSaveHook = func() { in <- true; <-out }
	defer func() { touSaveHook = nil }()
	done := make(chan bool, 2)
	go func() { m.save(fileConfig{}); done <- true }()
	<-in // the disk hangs
	asked := make(chan string, 1)
	go func() {
		m.edgeWant("192.0.2.2>192.0.2.1")
		m.edgeDead("192.0.2.2>192.0.2.1")
		m.mu.Lock()
		m.st.Want["192.0.2.3"] = "auto" // changed in place while the old state is written
		m.st.Auto.LossPct = 7
		m.mu.Unlock()
		asked <- m.viaOf("192.0.2.1", "192.0.2.2")
	}()
	select {
	case v := <-asked:
		if v != "udp" {
			t.Fatal(v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the link code waits for the disk")
	}
	go func() { m.save(fileConfig{}); done <- true }()
	close(out)
	<-done
	<-done
	if s := loadTouState(m.state); len(s.Want) != 2 || s.Auto == nil || s.Auto.LossPct != 7 {
		t.Fatalf("%+v", s)
	}
}

// A carrier that just came up has no counts yet: that is not a loss of 0. One
// whose service never tells them (rc15p30) is judged by its last 5 s.
func TestTouNoteSentFirstCounts(t *testing.T) {
	c, _ := tou.AutoConf{WindowS: 20}.Norm()
	now := time.Unix(1e9, 0)
	r := &touRun{sw: newSwitch(engine.TouPair{})}
	step := func(n int, cur [2]uint64, pct float64) {
		for range n {
			now = now.Add(time.Second)
			r.noteSent(now, c, 0, cur, pct)
			r.noteSent(now, c, 1, cur, pct)
			r.sw.Tick(now, "auto", c, true, pct)
		}
	}
	step(15, [2]uint64{}, 0)
	if _, u := r.sw.Sides(now, c); u[0] != -1 || u[1] != -1 {
		t.Fatalf("believed %v before any count", u)
	}
	step(1, [2]uint64{100, 22}, 22)
	step(1, [2]uint64{400, 88}, 22)
	if _, u := r.sw.Sides(now, c); u[1] < 21 || u[1] > 23 {
		t.Fatal(u)
	}
	r = &touRun{sw: newSwitch(engine.TouPair{})}
	step(60, [2]uint64{}, 12)
	if _, u := r.sw.Sides(now, c); u[0] < 11 || u[0] > 13 {
		t.Fatalf("an older service: %v", u)
	}
}

// GRE pairs live in a file and a service of their own: what an older carrier
// process reads stays as it was.
func TestGREBesideUDP(t *testing.T) {
	d := t.TempDir()
	defer func(o string) { configPath = o }(configPath)
	configPath = filepath.Join(d, "hs2-x.json")
	m := &touMgr{edge: true, logf: t.Logf}
	m.conf, m.state = touFiles(configPath)
	u := engine.TouPair{K: "192.0.2.1", I: "192.0.2.2", UDP: "192.0.2.1:7000", KIn: "198.18.0.2", IIn: "198.18.0.3", MTU: 1400}
	g := engine.TouPair{K: "192.0.2.1", I: "192.0.2.3", UDP: "192.0.2.1:7000", KIn: "198.18.0.4", IIn: "198.18.0.5", MTU: 1400, Proto: "gre"}
	if checkTouPair(g) != nil {
		t.Fatal(checkTouPair(g))
	}
	bad := g
	if bad.Proto = "ipip"; checkTouPair(bad) == nil {
		t.Fatal("an unknown carrier")
	}
	if err := os.WriteFile(configPath, []byte(`{"shared_key":"`+touTestKey+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	save := func(p ...engine.TouPair) (udp, gre string) {
		t.Helper()
		if err := m.saveFiles(touState{Pairs: p}, touTestIran()); err != nil {
			t.Fatal(err)
		}
		a, _ := os.ReadFile(m.conf)
		b, _ := os.ReadFile(touGREConf(m.conf))
		return string(a), string(b)
	}
	alone, none := save(u)
	both, gre := save(u, g)
	if alone != both || none != "" || strings.Contains(both, "proto") || !strings.Contains(gre, `"proto": "gre"`) {
		t.Fatalf("%s\n%s", both, gre)
	}
	c, _, err := tou.LoadConfig(touGREConf(m.conf))
	if err != nil || len(c.Paths) != 1 {
		t.Fatal(err)
	}
	if a, b := save(u); a != alone || b != "" {
		t.Fatal("the GRE file stays")
	}
	x := touKinds[1].text("/x/hs2")
	if !strings.Contains(x, "/%i.gre.json") || !strings.Contains(x, "CAP_NET_RAW") || strings.Contains(touKinds[0].text("/x/hs2"), "CAP_NET_RAW") {
		t.Fatal(x)
	}
	if x := touKinds[2].text("/x/hs2"); !strings.Contains(x, "/%i.gre6.json") || !strings.Contains(x, "CAP_NET_RAW") || touKinds[2].unit("/etc/hs2/a.json") != "hs2-tougre6@a.service" {
		t.Fatal(x)
	}
	ir, kh := touTestIran(), touTestIran()
	ir.LB.Iran[0].Via, kh.Mode, kh.LB.UDPListen = "gre", "listen", &lbUDPListen{Port: 7000, GRE: true}
	a4, a6, g6 := touTestIran(), touTestIran(), touTestIran() // auto: GRE's service too
	g6.LB.Iran[0] = lbIP{IP: "2001:db8::2", Weight: 50, Via: "gre"}
	a4.LB.Iran[0].Via, a6.LB.Iran[0] = "auto", lbIP{IP: "auto6", Weight: 50, Via: "auto"}
	for _, y := range []struct {
		fc             fileConfig
		udp, gre, gre6 bool
	}{{ir, false, true, false}, {kh, true, true, true}, {touTestIran(), false, false, false}, {a4, true, true, false}, {a6, true, false, true}, {g6, false, false, true}} {
		b, _ := json.Marshal(y.fc)
		if touKinds[0].wanted(b) != y.udp || touKinds[1].wanted(b) != y.gre || touKinds[2].wanted(b) != y.gre6 {
			t.Errorf("wanted %+v", y)
		}
	}
	for _, y := range []struct {
		s    touPairStatus
		want string
	}{{touPairStatus{Path: "a > b", UDP: "k", Proto: "gre", State: "up", On: true, Why: "set to gre", At: 1}, "GRE a > b (Kharej k): open"},
		{touPairStatus{Path: "a > b", UDP: "k", Proto: "gre", State: "down", Why: "GRE does not get through", At: 1}, "new links: TCP"}} {
		if l := touLines(lbStatus{Tou: []touPairStatus{y.s}})[0]; !strings.Contains(l, y.want) || strings.Contains(l, "UDP") {
			t.Error(l)
		}
	}
}
