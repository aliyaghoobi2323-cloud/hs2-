package main

import (
	"strings"
	"testing"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
)

func TestL523V6ShareIranSide(t *testing.T) {
	n := 60.0
	rows := []engine.LBPathView{
		{Local: "10.0.0.1", Remote: "1.1.1.1", SharePct: 30, Users: 30, Links: 3, NewPct: &n},
		{Local: "10.0.0.1", Remote: "1.1.1.2", SharePct: 30, Users: 30, Links: 3},
		{Local: "2001:db8::1", Remote: "2001:db8::9", SharePct: 40, Users: 20, Links: 4},
	}
	v := v6ShareOf(rows, true)
	if v == nil || len(v.IPs) != 2 {
		t.Fatalf("%+v", v)
	}
	if v.V4.TargetPct != 60 || v.V6.TargetPct != 40 || v.V4.UsersPct != 75 || v.V6.UsersPct != 25 || v.V4.LinksPct != 60 {
		t.Fatalf("v4 %+v v6 %+v", v.V4, v.V6)
	}
	if v.V4.NewPct == nil || *v.V4.NewPct != 60 || v.V6.NewPct == nil || *v.V6.NewPct != 0 {
		t.Fatal("new pct")
	}
	if !strings.Contains(v.line(), "v4 t60/u75/l60/n60 · v6 t40/u25/l40/n0") {
		t.Fatal(v.line())
	}
}

func TestL523V6ShareKharejSide(t *testing.T) {
	rows := []engine.LBPathView{
		{Local: "1.1.1.1", Remote: "10.0.0.1", SharePct: 50, Users: 10, Links: 2},
		{Local: "1.1.1.2", Remote: "10.0.0.1", SharePct: 25, Users: 10, Links: 2},
		{Local: "1.1.1.1", Remote: "10.0.0.2,10.0.0.3", SharePct: 25, Users: 0, Links: 0},
	}
	v := v6ShareOf(rows, false)
	if len(v.IPs) != 2 || v.IPs[0].IP != "10.0.0.1" || v.IPs[0].TargetPct != 75 || v.IPs[0].UsersPct != 100 || v.IPs[1].Fam != "v4" {
		t.Fatalf("%+v", v.IPs)
	}
	if v.V6.TargetPct != 0 || v.V6.UsersPct != 0 || v.V4.NewPct != nil {
		t.Fatalf("%+v", v.V6)
	}
	if v6ShareOf(nil, false) != nil {
		t.Fatal("no rows")
	}
}

func TestL523V6ShareLogEvery(t *testing.T) {
	var got []string
	l := &v6shareLog{logf: func(f string, a ...any) { got = append(got, f) }}
	rows := []engine.LBPathView{{Local: "10.0.0.1", Remote: "1.1.1.1", SharePct: 100, Users: 1, Links: 1}}
	t0 := time.Now()
	l.note(v6ShareOf(rows, true), t0)
	l.note(v6ShareOf(rows, true), t0.Add(time.Second)) // within the minute
	l.note(v6ShareOf(rows, true), t0.Add(61*time.Second))
	rows = append(rows, engine.LBPathView{Local: "2001:db8::1", Remote: "2001:db8::9", SharePct: 10, Users: 1, Links: 1})
	l.note(v6ShareOf(rows, true), t0.Add(70*time.Second)) // changed but too soon
	l.note(v6ShareOf(rows, true), t0.Add(125*time.Second))
	l.note(nil, t0.Add(300*time.Second))
	if len(got) != 2 {
		t.Fatalf("lines %d", len(got))
	}
}

func TestL523UpgMapKeys(t *testing.T) {
	if _, ok := b449jUpgMap(engine.B449jUpgSnap{IranKept: 1})["l523_seen"]; ok {
		t.Fatal("l523 keys without any l523 count")
	}
	m := b449jUpgMap(engine.B449jUpgSnap{IranKept: 1, L523: engine.L523UpgSnap{Seen: 1}})
	if _, ok := m["l523_seen"]; !ok {
		t.Fatal("l523_seen missing")
	}
	if _, ok := m["l523_noconn"]; !ok {
		t.Fatal("l523_noconn missing")
	}
}
