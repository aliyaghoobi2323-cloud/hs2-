package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
)

func l494Setup(t *testing.T, alive map[int]bool) string {
	t.Helper()
	old := statusRunDir
	statusRunDir = t.TempDir()
	t.Cleanup(func() { statusRunDir = old })
	oa := lbDrainPidAlive
	lbDrainPidAlive = func(pid int) bool { return alive[pid] }
	t.Cleanup(func() { lbDrainPidAlive = oa })
	return "/etc/hs2/t1.json"
}

func l494Own() ([]engine.LBPathView, *engine.LBPathView) {
	p := []engine.LBPathView{
		{Local: "1.1.1.1", Remote: "2.2.2.2", Target: 40, Links: 40, Users: 800, DownMbit: 50, UpMbit: 5, DownMB: 1000, UpMB: 100},
		{Local: "1.1.1.3", Remote: "2.2.2.2", Target: 20, Links: 20, Users: 400, DownMbit: 25, UpMbit: 2.5, DownMB: 500, UpMB: 50},
	}
	return p, &engine.LBPathView{Links: 60, Target: 60, Users: 1200, DownMbit: 75, UpMbit: 7.5, DownMB: 1500, UpMB: 150}
}

func l494Old(pid int, upd int64) lbDrainFile {
	return lbDrainFile{PID: pid, Updated: upd, Until: upd + 1800, Since: 1000,
		Paths: []engine.LBPathView{
			{Local: "1.1.1.1", Remote: "2.2.2.2", Links: 80, Users: 2600, DownMbit: 130, UpMbit: 13, DownMB: 9000, UpMB: 900},
			{Local: "1.1.1.9", Remote: "2.2.2.2", Links: 10, Users: 100, DownMbit: 10, UpMbit: 1, DownMB: 700, UpMB: 70},
		},
		Total: &engine.LBPathView{Links: 90, Users: 2700, DownMbit: 140, UpMbit: 14, DownMB: 9700, UpMB: 970}}
}

func l494WriteDrain(t *testing.T, cfg string, d lbDrainFile) {
	t.Helper()
	b, _ := json.Marshal(d)
	if err := os.WriteFile(lbDrainPath(cfg), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func l494Apply(v *lbDrainView, handed bool) liveStatus {
	var ls liveStatus
	ls.LBPaths, ls.LBTotal = l494Own()
	v.apply(&ls, handed)
	return ls
}

// No ZDU: the status is as before (no *_all, no lb_drain), plus lb_since.
func TestL494NoDrainUnchanged(t *testing.T) {
	cfg := l494Setup(t, nil)
	v := newLBDrainView(cfg)
	ls := l494Apply(v, false)
	if ls.LBPathsAll != nil || ls.LBTotalAll != nil || ls.LBDrain != nil {
		t.Fatalf("merged fields without a drain: %+v %+v %+v", ls.LBPathsAll, ls.LBTotalAll, ls.LBDrain)
	}
	if ls.LBSince != v.start {
		t.Fatalf("lb_since %d, want the cold start %d", ls.LBSince, v.start)
	}
	if lbPathLines(ls)[2] != lbPathLine("total", *ls.LBTotal) {
		t.Fatal("hs2 status total line changed without a drain")
	}
}

// A live draining old process: its links, users, Mbit/s and bytes are added
// per path; a path only it has gets its own row; the note names it.
func TestL494MergeLiveDraining(t *testing.T) {
	cfg := l494Setup(t, map[int]bool{4242: true})
	v := newLBDrainView(cfg)
	v.init(true)
	now := time.Now().Unix()
	l494WriteDrain(t, cfg, l494Old(4242, now-3))
	ls := l494Apply(v, true)
	if len(ls.LBPathsAll) != 3 || ls.LBTotalAll == nil || ls.LBDrain == nil {
		t.Fatalf("merged: %d rows, total %v, drain %v", len(ls.LBPathsAll), ls.LBTotalAll, ls.LBDrain)
	}
	r := ls.LBPathsAll[0]
	if r.Links != 120 || r.Users != 3400 || r.DownMbit != 180 || r.DownMB != 10000 || r.OldLinks != 80 || r.Target != 40 {
		t.Fatalf("path 1 merged: %+v", r)
	}
	if r := ls.LBPathsAll[2]; !r.OldOnly || r.State != "draining" || r.Links != 10 || r.Target != 0 {
		t.Fatalf("old-only row: %+v", r)
	}
	tot := ls.LBTotalAll
	if tot.Users != 3900 || tot.Links != 150 || tot.DownMbit != 215 || tot.DownMB != 11200 || tot.OldUsers != 2700 {
		t.Fatalf("total merged: %+v", tot)
	}
	if d := ls.LBDrain; d.PID != 4242 || d.Users != 2700 || d.Links != 90 || d.Until != now-3+1800 {
		t.Fatalf("drain note: %+v", d)
	}
	// own rows stay this process's (alerts, doctor)
	if ls.LBPaths[0].Users != 800 || ls.LBTotal.Users != 1200 {
		t.Fatal("own lb_paths changed")
	}
	lines := lbPathLines(ls)
	if !strings.Contains(lines[len(lines)-1], "incl. draining old process (pid 4242): 90 links, 2700 users") {
		t.Fatalf("hs2 status note: %q", lines[len(lines)-1])
	}
	if _, err := os.Stat(lbDrainPath(cfg)); err != nil {
		t.Fatal("live draining file removed")
	}
}

// A stale file is not shown: an old process that stopped writing (alive pid)
// is ignored and kept; a dead pid's file is folded once and removed; our own
// pid's file is ignored.
func TestL494StaleIgnored(t *testing.T) {
	alive := map[int]bool{4242: true}
	cfg := l494Setup(t, alive)
	v := newLBDrainView(cfg)
	v.init(true)
	now := time.Now().Unix()
	l494WriteDrain(t, cfg, l494Old(4242, now-60))
	ls := l494Apply(v, true)
	if ls.LBDrain != nil || ls.LBPathsAll != nil {
		t.Fatalf("stale (60 s) file shown: %+v", ls.LBDrain)
	}
	if _, err := os.Stat(lbDrainPath(cfg)); err != nil {
		t.Fatal("stale file of a live pid removed")
	}
	l494WriteDrain(t, cfg, l494Old(v.pid, now))
	if ls := l494Apply(v, true); ls.LBDrain != nil {
		t.Fatal("own pid's file shown")
	}
	// the old pid died: folded once, file gone
	l494WriteDrain(t, cfg, l494Old(4242, now-1))
	alive[4242] = false
	ls = l494Apply(v, true)
	if ls.LBDrain != nil {
		t.Fatal("dead pid's file shown")
	}
	if _, err := os.Stat(lbDrainPath(cfg)); !os.IsNotExist(err) {
		t.Fatal("dead pid's file not removed")
	}
	if ls.LBTotalAll == nil || ls.LBTotalAll.DownMB != 1500+9700 || ls.LBTotalAll.Users != 1200 {
		t.Fatalf("folded total: %+v", ls.LBTotalAll)
	}
	// the same file again (a racing final write): not folded twice
	l494WriteDrain(t, cfg, l494Old(4242, now))
	ls = l494Apply(v, true)
	if ls.LBTotalAll.DownMB != 1500+9700 {
		t.Fatalf("folded twice: %v", ls.LBTotalAll.DownMB)
	}
	// very old file with a (reused) live pid: folded too
	alive[5555] = true
	l494WriteDrain(t, cfg, l494Old(5555, now-3*3600))
	ls = l494Apply(v, true)
	if ls.LBDrain != nil || ls.LBTotalAll.DownMB != 1500+2*9700 {
		t.Fatalf("reused-pid file: drain %v total %v", ls.LBDrain, ls.LBTotalAll.DownMB)
	}
}

// Totals carried: the old process's final bytes are kept in the carry file;
// a later process taken over keeps them (and lb_since), a cold start resets.
func TestL494TotalsCarried(t *testing.T) {
	alive := map[int]bool{}
	cfg := l494Setup(t, alive)
	// generation 1: cold start
	g1 := newLBDrainView(cfg)
	g1.start = 1000
	g1.pid = 1
	l494Apply(g1, false)
	// generation 2 takes over; g1 drains, then exits
	g2 := newLBDrainView(cfg)
	g2.start, g2.pid = 2000, 2
	alive[1] = true
	now := time.Now().Unix()
	d := l494Old(1, now)
	d.Since = g1.since()
	d.Final = true
	l494WriteDrain(t, cfg, d)
	ls := l494Apply(g2, true)
	if ls.LBDrain == nil || ls.LBSince != 1000 {
		t.Fatalf("during drain: drain %v since %d", ls.LBDrain, ls.LBSince)
	}
	alive[1] = false
	ls = l494Apply(g2, true)
	if ls.LBTotalAll == nil || ls.LBTotalAll.DownMB != 1500+9700 || ls.LBPathsAll[0].DownMB != 1000+9000 || ls.LBSince != 1000 {
		t.Fatalf("after drain: %+v rows %+v since %d", ls.LBTotalAll, ls.LBPathsAll, ls.LBSince)
	}
	// generation 3 takes over from g2: the carry file keeps g1's bytes
	g3 := newLBDrainView(cfg)
	g3.start, g3.pid = 3000, 3
	ls = l494Apply(g3, true)
	if ls.LBTotalAll == nil || ls.LBTotalAll.DownMB != 1500+9700 || ls.LBSince != 1000 {
		t.Fatalf("next takeover: %+v since %d", ls.LBTotalAll, ls.LBSince)
	}
	// a cold start: totals and since start anew, a leftover draining file goes
	l494WriteDrain(t, cfg, l494Old(77, now))
	g4 := newLBDrainView(cfg)
	g4.start, g4.pid = 4000, 4
	ls = l494Apply(g4, false)
	if ls.LBTotalAll != nil || ls.LBSince != 4000 {
		t.Fatalf("cold start kept totals: %+v since %d", ls.LBTotalAll, ls.LBSince)
	}
	if _, err := os.Stat(lbDrainPath(cfg)); !os.IsNotExist(err) {
		t.Fatal("cold start left a draining file")
	}
}

// The old process's writer: its own rows only, the drain end, and final.
func TestL494DrainWriter(t *testing.T) {
	cfg := l494Setup(t, nil)
	zduDrainUntil.Store(12345)
	t.Cleanup(func() { zduDrainUntil.Store(0) })
	w := &lbDrainWriter{path: lbDrainPath(cfg), since: 1000}
	w.write(engine.PoolStats{}, false)
	if _, err := os.Stat(w.path); !os.IsNotExist(err) {
		t.Fatal("written without lb paths")
	}
	p, tot := l494Own()
	w.write(engine.PoolStats{Paths: p, PathTotal: tot}, true)
	var d lbDrainFile
	if !readJSONFile(w.path, &d) || d.PID != os.Getpid() || d.Until != 12345 || !d.Final || d.Since != 1000 || d.Total.Users != 1200 {
		t.Fatalf("draining file: %+v", d)
	}
}
