package main

import (
	"math"
	"strings"
	"testing"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
)

const l508v6 = "2001:db8:5::94d2"

// The main tunnel's lists (2026-12-07): the kharej exit dials in reverse
// with {116 34, 91 33, auto6 (resolved) 33}; the Iran list is announced.
func l508ProdConfig() (fileConfig, []engine.LBAdvertIP) {
	fc := fileConfig{Mode: "listen", Carrier: "l3mtcp", Reverse: true, Addr: "203.0.113.41:443", BindLocalIP: "198.51.100.113",
		LB: &lbConfig{Enabled: true, Mode: "auto",
			Kharej: []lbIP{{IP: "198.51.100.113", Weight: 34}, {IP: "203.0.113.67", Weight: 33}, {IP: "2001:db8:a:c010:1eec::1", Weight: 33}}}}
	adv := []engine.LBAdvertIP{{IP: "203.0.113.41", Weight: 13}, {IP: "203.0.113.10", Weight: 13}, {IP: "203.0.113.30", Weight: 13},
		{IP: "203.0.113.50", Weight: 13}, {IP: "203.0.113.60", Weight: 12}, {IP: "203.0.113.20", Weight: 12},
		{IP: l508v6, Weight: 12}, {IP: "203.0.113.87", Weight: 12}}
	return fc, adv
}

// l508Shares: each Iran IP's share of the total path weight, in %.
func l508Shares(t *testing.T, ps []engine.LBPath) map[string]float64 {
	t.Helper()
	tot := 0
	for _, p := range ps {
		tot += p.Weight
	}
	out := map[string]float64{}
	for _, p := range ps {
		out[p.Remote] += 100 * float64(p.Weight) / float64(tot)
	}
	return out
}

func TestL508V6ShareProd(t *testing.T) {
	fc, adv := l508ProdConfig()
	t.Setenv("HS2_L508_V6SHARE", "0")
	before, err := lbPathsAdvert(fc, adv)
	if err != nil {
		t.Fatal(err)
	}
	sb := l508Shares(t, before)
	t.Setenv("HS2_L508_V6SHARE", "1")
	after, err := lbPathsAdvert(fc, adv)
	if err != nil {
		t.Fatal(err)
	}
	sa := l508Shares(t, after)
	t.Logf("v6 share: before %.1f%%, after %.1f%%; 203.0.113.41: before %.1f%%, after %.1f%%", sb[l508v6], sa[l508v6], sb["203.0.113.41"], sa["203.0.113.41"])
	if sb[l508v6] > 7 { // the bug: half an IPv4 Iran IP's share
		t.Fatalf("before: v6 %.1f%% (expected ~6.3%%)", sb[l508v6])
	}
	if math.Abs(sa[l508v6]-12) > 0.1 || math.Abs(sa["203.0.113.41"]-13) > 0.1 {
		t.Fatalf("after: v6 %.2f%% (want 12), 203.0.113.41 %.2f%% (want 13)", sa[l508v6], sa["203.0.113.41"])
	}
	// Same paths (names, primary, family pairing), only the weights differ.
	if len(before) != len(after) {
		t.Fatalf("%d paths before, %d after", len(before), len(after))
	}
	np := 0
	for i := range before {
		if before[i].Name() != after[i].Name() || before[i].Primary != after[i].Primary {
			t.Fatalf("path %d: %s/%v vs %s/%v", i, before[i].Name(), before[i].Primary, after[i].Name(), after[i].Primary)
		}
		if after[i].Primary {
			np++
		}
		if strings.Contains(after[i].Local, ":") != strings.Contains(after[i].Remote, ":") {
			t.Fatalf("cross-family path %s", after[i].Name())
		}
		if after[i].Weight <= 0 {
			t.Fatalf("path %s weight %d", after[i].Name(), after[i].Weight)
		}
	}
	if np != 1 {
		t.Fatalf("%d primaries", np)
	}
	// The kharej IPv4s still split each IPv4 Iran IP 34:33.
	var w116, w91 int
	for _, p := range after {
		if p.Remote == "203.0.113.41" {
			if p.Local == "198.51.100.113" {
				w116 = p.Weight
			} else {
				w91 = p.Weight
			}
		}
	}
	if r := float64(w116) / float64(w91); math.Abs(r-34.0/33) > 0.01 {
		t.Fatalf("116:91 on one Iran IP = %d:%d", w116, w91)
	}
	// The local list (no advert) builds the same weights.
	fc.LB.Iran = nil
	for _, a := range adv {
		fc.LB.Iran = append(fc.LB.Iran, lbIP{IP: a.IP, Weight: a.Weight})
	}
	loc, err := lbPaths(fc)
	if err != nil {
		t.Fatal(err)
	}
	for i := range loc {
		if loc[i].Name() != after[i].Name() || loc[i].Weight != after[i].Weight {
			t.Fatalf("local list path %d: %s %d vs advert %s %d", i, loc[i].Name(), loc[i].Weight, after[i].Name(), after[i].Weight)
		}
	}
}

// Iran dials (forward): the shares are per local (Iran) IP the same way.
func TestL508V6ShareIranDials(t *testing.T) {
	t.Setenv("HS2_L508_V6SHARE", "1")
	fc := fileConfig{Mode: "dial", Carrier: "l3mtcp", Addr: "198.51.100.113:443", BindLocalIP: "203.0.113.41",
		LB: &lbConfig{Enabled: true, Mode: "auto",
			Iran:   []lbIP{{IP: "203.0.113.41", Weight: 50}, {IP: "203.0.113.30", Weight: 25}, {IP: l508v6, Weight: 25}},
			Kharej: []lbIP{{IP: "198.51.100.113", Weight: 34}, {IP: "203.0.113.67", Weight: 33}, {IP: "2001:db8:a:c010:1eec::1", Weight: 33}}}}
	ps, err := lbPaths(fc)
	if err != nil {
		t.Fatal(err)
	}
	tot, v6 := 0, 0
	for _, p := range ps {
		tot += p.Weight
		if p.Local == l508v6 {
			v6 += p.Weight
		}
	}
	if s := 100 * float64(v6) / float64(tot); math.Abs(s-25) > 0.1 {
		t.Fatalf("v6 Iran IP share %.2f%%, want 25", s)
	}
}
