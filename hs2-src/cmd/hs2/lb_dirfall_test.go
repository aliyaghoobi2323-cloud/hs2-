package main

import (
	"context"
	"encoding/json"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tou"
)

// Iran parks for an emergency only on a reverse path whose carrier is closed,
// and only at a Kharej that said it knows this.
func TestFallTargets(t *testing.T) {
	defer func(v bool) { fallOn = v }(fallOn)
	fallOn = true
	fc := dirTestIran()
	fc.LB.Iran = []lbIP{{IP: "192.0.2.1", Weight: 50, Via: "gre"}, {IP: "192.0.2.2", Weight: 50}, {IP: "192.0.2.3", Weight: 50, Via: "gre", Dir: "direct", DirectHost: "own.example.com:2083"}}
	r := &directResolver{m: map[string]*directAnswer{}, logf: t.Logf, look: func(context.Context, string) ([]netip.Addr, error) { return nil, nil }}
	pair := engine.TouPair{K: "198.51.100.1", I: "192.0.2.1", UDP: "198.51.100.1:7000", Proto: "gre", KIn: "198.18.0.2", IIn: "198.18.0.3", On: true}
	m := &touMgr{edge: true, stat: map[string]*tou.Status{pairKey(pair): {State: "up", Usable: true}}}
	m.st.Pairs = []engine.TouPair{pair}
	get := func() []engine.DirectTarget { return m.fallTargets(fc, r, nil) }
	if l := get(); len(l) != 0 {
		t.Fatalf("an older Kharej: %v", l)
	}
	m.st.Fall = "k.example.com:2083"
	if l := get(); len(l) != 0 {
		t.Fatalf("the carrier works: %v", l)
	}
	m.stat[pairKey(pair)].Usable = false
	l := get()
	if len(l) != 1 || l[0] != (engine.DirectTarget{Local: "192.0.2.1", Addr: "198.51.100.1:2083", Host: "k.example.com", Fall: true, Probe: true}) {
		t.Fatalf("%+v", l)
	}
	m.stat[pairKey(pair)].Usable, m.st.Pairs[0].On = true, false // it opened, but Kharej does not use it yet
	if len(get()) != 1 {
		t.Fatal("parked no more before the links are in the carrier")
	}
	m.st.FallSplit = true // l105: a Kharej that may ask for split
	if l := get(); len(l) != 1 || !l[0].AskSplit {
		t.Fatalf("%+v", l)
	}
	m.st.FallSplit = false
	m.st.Pairs[0].I, m.st.Pairs[0].On = "192.0.2.3", false
	if l := m.fallTargets(fc, r, []engine.DirectTarget{{Local: "192.0.2.3"}}); len(l) != 1 || !l[0].Probe || l[0].AskSplit {
		t.Fatalf("a direct path parks by itself: %+v", l)
	}
	fallOn = false
	m.st.Pairs[0].I = "192.0.2.1"
	if len(get()) != 0 {
		t.Fatal("HS2_L95_DIRFALL=0")
	}
}

// The block's new field is absent when there is nothing to say, and an older
// side's block reads as one without it.
func TestFallBlock(t *testing.T) {
	b, _ := json.Marshal(engine.TouBlock{})
	if strings.Contains(string(b), "fall") {
		t.Fatal(string(b))
	}
}

func TestFallWords(t *testing.T) {
	deepLang = "fa"
	defer func() { deepLang = "en" }()
	for _, s := range []string{
		"emergency: no carrier open; reverse TCP does not get through; new links go over direct TCP until the carrier or reverse TCP works",
		"no carrier open; reverse TCP loses 20%; direct TCP passes only downloads: not used",
		"no carrier open; direct TCP is not measured yet",
		"emergency: no carrier open; reverse TCP does not get through, direct TCP passes only downloads; new links are split ones until the carrier or reverse TCP works",
		"no carrier open; reverse TCP works (loss 0%)",
		"no carrier open; reverse TCP does not get through; no other direction to use: no direct listener here (hs2 lb direct-listen)",
		"no carrier open; reverse TCP does not get through; direct TCP: no connection from the Iran side",
	} {
		x := strings.NewReplacer("TCP", "", "hs2 lb direct-listen", "").Replace(whyText(s))
		if strings.ContainsAny(x, "abcdefghijklmnopqrstuvwxyz") {
			t.Errorf("%s", x)
		}
	}
}

// Kharej remembers an emergency while the carrier is open, but it is in force
// only without one; a listener made anew by a reload hears of it too, and none
// at all does no harm.
func TestFallInForce(t *testing.T) {
	defer func(v bool) { fallOn = v }(fallOn)
	fallOn = true
	const k, i = "198.51.100.1", "192.0.2.1"
	lb, err := engine.NewLB([]engine.LBPath{{Local: k, Remote: i, Addr: i + ":443", Weight: 100, Primary: true}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	x := &directExit{hub: engine.NewDirectHub(t.Logf), told: "k.example.com:2083"}
	defer curDirect.Store(curDirect.Swap(x))
	now := time.Now()
	m := &touMgr{lb: lb, logf: t.Logf, falls: map[string]*fallPath{k + ">" + i: {f: engine.DirFall{On: true, Since: now}}}}
	m.st.Want, m.st.Fall = map[string]string{i: "gre"}, "1"
	m.st.Pairs = []engine.TouPair{{K: k, I: i, Proto: "gre"}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // no probe gets anywhere
	tick := func(what string, open, want bool) {
		t.Helper()
		now = now.Add(time.Second)
		m.mu.Lock()
		m.st.Pairs[0].On = open
		m.mu.Unlock()
		m.fallTick(ctx, fileConfig{}, lb.Paths(), now)
		if h := x.get(); h != nil {
			if d, on := h.Falling(k, i); on != want || on && !d {
				t.Fatalf("%s: in force %v (direct %v), want %v", what, on, d, want)
			}
		}
	}
	tick("the carrier is closed", false, true)
	tick("the carrier is back", true, false)
	if !m.falls[k+">"+i].f.On {
		t.Fatal("forgotten at once")
	}
	x.hub = engine.NewDirectHub(t.Logf)
	tick("closed again, with a new listener", false, true)
	x.hub = nil
	tick("no listener", false, false)
	m.st.Fall = "" // and the path is dropped
	tick("no listener, an older Iran side", false, false)
	if len(m.falls) != 0 {
		t.Fatal("still kept")
	}
}

// via auto on plain TCP while a carrier works: that is for auto to take, no
// emergency. One that began without a carrier goes on until auto takes one,
// and is not remembered then.
func TestFallAuto(t *testing.T) {
	defer func(v bool) { fallOn = v }(fallOn)
	fallOn = true
	const k, i = "198.51.100.1", "192.0.2.1"
	lb, err := engine.NewLB([]engine.LBPath{{Local: k, Remote: i, Addr: i + ":443", Weight: 100, Primary: true}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	x := &directExit{hub: engine.NewDirectHub(t.Logf), told: "k.example.com:2083"}
	defer curDirect.Store(curDirect.Swap(x))
	now, pair := time.Now(), engine.TouPair{K: k, I: i}
	m := &touMgr{lb: lb, logf: t.Logf, falls: map[string]*fallPath{}, stat: map[string]*tou.Status{pairKey(pair): {State: "up", Usable: true}}}
	m.st.Want, m.st.Fall, m.st.Pairs = map[string]string{i: "auto"}, "1", []engine.TouPair{pair}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tick := func() *fallPath {
		now = now.Add(time.Second)
		m.fallTick(ctx, fileConfig{}, lb.Paths(), now)
		return m.falls[k+">"+i]
	}
	if f := tick(); !f.f.Shut().IsZero() {
		t.Fatal("no carrier, with one that works")
	}
	m.stat[pairKey(pair)].Usable = false
	f := tick()
	if f.f.Shut().IsZero() {
		t.Fatal("the carrier is closed")
	}
	m.mu.Lock()
	f.f.On, f.f.Since = true, now
	m.stat[pairKey(pair)].Usable = true
	m.mu.Unlock()
	tick()
	if _, on := x.hub.Falling(k, i); !on {
		t.Fatal("left before auto took the carrier")
	}
	m.mu.Lock()
	m.st.Pairs[0].On = true
	m.mu.Unlock()
	tick()
	m.mu.Lock()
	m.st.Pairs[0].On = false // TCP is well again, says auto
	m.mu.Unlock()
	tick()
	if _, on := x.hub.Falling(k, i); on || f.f.On {
		t.Fatal("remembered")
	}
}
