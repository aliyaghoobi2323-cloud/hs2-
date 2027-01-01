package main

import (
	"slices"
	"testing"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tou"
)

// Iran's carrier gets its own other addresses, and only when it knows up_via.
func TestSplitWaysConf(t *testing.T) {
	m := &touMgr{edge: true}
	cfg := fileConfig{LB: &lbConfig{Iran: []lbIP{{IP: "10.0.0.3"}, {IP: "10.0.0.2"}, {IP: "2001:db8::6"}, {IP: "auto6"}}}}
	st := touState{Split: true, UpTo: []string{"10.0.0.1", "2001:db8::1"}}
	p := tou.PathConfig{Proto: "gre", Local: "10.0.0.2:0", Remote: "10.0.0.1:7000"}
	old := p
	if m.splitWays(st, cfg)(&old); len(old.UpVia) != 0 || old.UpTo != "" {
		t.Fatal("an older carrier got fields it refuses", old)
	}
	m.canSplit[0].Store(true)
	if m.splitWays(st, cfg)(&p); !slices.Equal(p.UpVia, []string{"10.0.0.3", "2001:db8::6", "tcp0", "tcp1", "rawtcp"}) || p.UpTo != "2001:db8::1" {
		t.Fatal(p.UpVia, p.UpTo)
	}
	q := tou.PathConfig{Proto: "gre", Local: "10.0.0.2:0", Remote: "10.0.0.1:7000"}
	st.UpTo = nil // Kharej has no IPv6
	if m.splitWays(st, cfg)(&q); !slices.Equal(q.UpVia, []string{"10.0.0.3", "tcp0", "tcp1", "rawtcp"}) {
		t.Fatal(q.UpVia)
	}
}

func TestSplitUpTo(t *testing.T) {
	got := upTo([]engine.TouPair{{K: "10.0.0.9"}, {K: "2001:db8::5"}}, map[string]string{"10.0.0.10>10.1.0.1": "", "2001:db8::4>2001:db8::9#gre": ""}, nil)
	if !slices.Equal(got, []string{"10.0.0.9", "2001:db8::4"}) {
		t.Fatal(got)
	}
	// the lowest one is removed: Iran's packets go to the next before it leaves
	got = upTo([]engine.TouPair{{K: "10.0.0.9", I: "10.1.0.1"}, {K: "10.0.0.10", I: "10.1.0.1"}}, map[string]string{"10.0.0.9>10.1.0.1": "", "10.0.0.9>10.1.0.1#gre": "", "10.0.0.10>10.1.0.1": ""}, []string{"10.1.0.1>10.0.0.9"})
	if !slices.Equal(got, []string{"10.0.0.10"}) {
		t.Fatal(got)
	}
}

// Without the word of the other side nothing changes, and a relay is refused.
func TestSplitNeedsPeer(t *testing.T) {
	m := &touMgr{edge: true}
	m.st.Pairs = []engine.TouPair{{Proto: "gre"}}
	if m.splitUsed() {
		t.Fatal("used with an older Kharej")
	}
	if m.st.Split = true; m.splitUsed() != splitOn {
		t.Fatal("not used")
	}
	m.st.Pairs[0].Proto = ""
	if m.splitUsed() {
		t.Fatal("used without GRE")
	}
}
