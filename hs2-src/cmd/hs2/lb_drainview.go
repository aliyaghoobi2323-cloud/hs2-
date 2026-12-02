package main

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
)

// l494: the LB view across a ZDU hand-over (menu only; no wire change).
//
// During a ZDU drain the old process keeps its links and users until the
// drain end, but only the new process (MainPID) writes the status file: the
// menu showed about a third of the real load, and TOTAL D/U restarted at 0
// at every hand-over. Now:
//
//   - the draining old process publishes its own per-path view in
//     <cfg>.status.draining.json (pid, updated, drain end, lb_paths/lb_total
//     of this process only), every status tick and once more at its exit;
//   - the new process reads it on each write: while the old pid lives and the
//     file is fresh (lbDrainFresh) it adds the old process's links, users,
//     Mbit/s and bytes to each path (lb_paths_all / lb_total_all, lb_drain);
//     once the old pid is gone it folds the old process's final byte totals
//     into <cfg>.lbcarry.json (by pid, once) and removes the draining file;
//   - the carry file keeps the byte totals of every finished process since the
//     last cold start (lb_since); a cold start (no hand-over) starts it anew.
//
// lb_paths / lb_total stay this process's own rows (alerts and doctor read
// them unchanged); the *_all fields appear only while an old process drains
// or bytes were carried, so without a ZDU the status is as before (plus
// lb_since).

// lbDrainFresh: a draining file older than this is not shown (a hung or
// killed old process); lbDrainFoldAge: past this it is folded even if the pid
// still answers (a reused pid).
const (
	lbDrainFresh   = 15 * time.Second
	lbDrainFoldAge = 2 * time.Hour
)

// zduHandedOver: this process took over from an old one (set by the takeover
// before the status writer starts); its status keeps the carried totals.
var zduHandedOver atomic.Bool

// zduStatusHanded: from GO (before the drain proper) the new process writes
// the status; this old one publishes its own rows in the draining file
// (cleared again on a revert).
var zduStatusHanded atomic.Bool

// lbStatusElsewhere: this process no longer owns the status file.
func lbStatusElsewhere() bool { return engine.ZDUDraining() || zduStatusHanded.Load() }

// zduDrainUntil: the old process's drain deadline (unix s), for the note.
var zduDrainUntil atomic.Int64

// lbDrainFinal: the draining old process's last write, run just before its
// drain-end exit (nil when none).
var lbDrainFinal atomic.Pointer[func()]

func runLBDrainFinal() {
	if f := lbDrainFinal.Load(); f != nil {
		(*f)()
	}
}

// lbDrainPidAlive (tests replace it).
var lbDrainPidAlive = func(pid int) bool {
	if pid <= 0 {
		return false
	}
	_, err := os.Stat("/proc/" + strconv.Itoa(pid))
	return err == nil
}

func lbDrainPath(cfgPath string) string {
	return strings.TrimSuffix(statusPath(cfgPath), ".status.json") + ".status.draining.json"
}

func lbCarryPath(cfgPath string) string {
	return strings.TrimSuffix(statusPath(cfgPath), ".status.json") + ".lbcarry.json"
}

// lbDrainFile is what the draining old process publishes.
type lbDrainFile struct {
	PID     int                 `json:"pid"`
	Updated int64               `json:"updated"`
	Until   int64               `json:"until,omitempty"` // drain deadline (unix s)
	Since   int64               `json:"since,omitempty"` // its own lb_since
	Final   bool                `json:"final,omitempty"` // written at its exit
	Paths   []engine.LBPathView `json:"lb_paths,omitempty"`
	Total   *engine.LBPathView  `json:"lb_total,omitempty"`
}

// lbCarryPathMB is one path's carried bytes.
type lbCarryPathMB struct {
	Local  string  `json:"local"`
	Remote string  `json:"remote"`
	DownMB float64 `json:"down_mb"`
	UpMB   float64 `json:"up_mb"`
}

// lbCarry: byte totals of the finished processes since the last cold start.
type lbCarry struct {
	Since  int64           `json:"since"`
	Folded []int           `json:"folded_pids,omitempty"`
	DownMB float64         `json:"down_mb"`
	UpMB   float64         `json:"up_mb"`
	Paths  []lbCarryPathMB `json:"paths,omitempty"`
}

func (c *lbCarry) folded(pid int) bool {
	for _, p := range c.Folded {
		if p == pid {
			return true
		}
	}
	return false
}

func (c *lbCarry) empty() bool { return c.DownMB == 0 && c.UpMB == 0 && len(c.Paths) == 0 }

// fold adds a finished process's own totals (its final draining file).
func (c *lbCarry) fold(d *lbDrainFile) {
	if c.folded(d.PID) {
		return
	}
	c.Folded = append(c.Folded, d.PID)
	if n := len(c.Folded); n > 16 {
		c.Folded = c.Folded[n-16:]
	}
	if d.Since > 0 && (c.Since == 0 || d.Since < c.Since) {
		c.Since = d.Since
	}
	if d.Total != nil {
		c.DownMB += d.Total.DownMB
		c.UpMB += d.Total.UpMB
	}
	for _, p := range d.Paths {
		found := false
		for i := range c.Paths {
			if c.Paths[i].Local == p.Local && c.Paths[i].Remote == p.Remote {
				c.Paths[i].DownMB += p.DownMB
				c.Paths[i].UpMB += p.UpMB
				found = true
				break
			}
		}
		if !found {
			c.Paths = append(c.Paths, lbCarryPathMB{p.Local, p.Remote, p.DownMB, p.UpMB})
		}
	}
}

// lbDrainNote: the old process's share shown in the status.
type lbDrainNote struct {
	PID      int     `json:"pid"`
	Links    int     `json:"links"`
	Users    int     `json:"users"`
	DownMbit float64 `json:"down_mbit"`
	UpMbit   float64 `json:"up_mbit"`
	Until    int64   `json:"until,omitempty"`
}

// lbMergedPath is a row of lb_paths_all: the path summed over this process,
// the draining old one and the carried bytes; OldLinks/OldUsers are the old
// process's part (the menu keeps its links-vs-target colour on its own links).
type lbMergedPath struct {
	engine.LBPathView
	OldLinks int  `json:"old_links,omitempty"`
	OldUsers int  `json:"old_users,omitempty"`
	OldOnly  bool `json:"old_only,omitempty"` // only the draining process has this path
}

// lbDrainView is the new process's state across writes.
type lbDrainView struct {
	mu        sync.Mutex
	drainPath string
	carryPath string
	pid       int
	start     int64
	inited    bool
	carry     lbCarry
	now       func() time.Time
}

func newLBDrainView(cfgPath string) *lbDrainView {
	return &lbDrainView{drainPath: lbDrainPath(cfgPath), carryPath: lbCarryPath(cfgPath),
		pid: os.Getpid(), start: time.Now().Unix(), now: time.Now}
}

func readJSONFile(path string, v any) bool {
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return false
	}
	return json.Unmarshal(b, v) == nil
}

func (v *lbDrainView) saveCarry() {
	if b, err := json.Marshal(v.carry); err == nil {
		writeFileAtomicMode(v.carryPath, b, runFileMode())
	}
}

// init: a cold start begins a new carry; a hand-over keeps the old one.
func (v *lbDrainView) init(handedOver bool) {
	v.inited = true
	if handedOver && readJSONFile(v.carryPath, &v.carry) {
		if v.carry.Since == 0 {
			v.carry.Since = v.start
		}
		return
	}
	v.carry = lbCarry{}
	if !handedOver {
		v.carry.Since = v.start
		os.Remove(v.drainPath) // a leftover from a process before this cold start
	}
	v.saveCarry()
}

// since is the start of the totals (the last cold start).
func (v *lbDrainView) since() int64 {
	if v.carry.Since > 0 {
		return v.carry.Since
	}
	return v.start
}

// apply fills the merged fields of ls (own rows in ls.LBPaths / LBTotal).
func (v *lbDrainView) apply(ls *liveStatus, handedOver bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.inited {
		v.init(handedOver)
	}
	now := v.now().Unix()
	var old *lbDrainFile
	var d lbDrainFile
	if readJSONFile(v.drainPath, &d) && d.PID != v.pid {
		alive := lbDrainPidAlive(d.PID)
		age := time.Duration(now-d.Updated) * time.Second
		switch {
		case v.carry.folded(d.PID):
			os.Remove(v.drainPath)
		case !alive || age > lbDrainFoldAge:
			v.carry.fold(&d)
			v.saveCarry()
			os.Remove(v.drainPath)
		case age <= lbDrainFresh:
			old = &d
		}
	}
	ls.LBSince = v.since()
	if old == nil && v.carry.empty() {
		return
	}
	ls.LBPathsAll, ls.LBTotalAll, ls.LBDrain = mergeLBView(ls.LBPaths, ls.LBTotal, old, &v.carry)
}

// mergeLBView sums this process's rows, the draining old process's rows
// (nil: none) and the carried bytes per path (local > remote).
func mergeLBView(own []engine.LBPathView, ownTot *engine.LBPathView, old *lbDrainFile, carry *lbCarry) ([]lbMergedPath, *lbMergedPath, *lbDrainNote) {
	out := make([]lbMergedPath, 0, len(own))
	idx := map[string]int{}
	for _, p := range own {
		idx[p.Local+">"+p.Remote] = len(out)
		out = append(out, lbMergedPath{LBPathView: p})
	}
	var tot lbMergedPath
	if ownTot != nil {
		tot.LBPathView = *ownTot
	}
	var note *lbDrainNote
	if old != nil {
		note = &lbDrainNote{PID: old.PID, Until: old.Until}
		for _, p := range old.Paths {
			k := p.Local + ">" + p.Remote
			i, ok := idx[k]
			if !ok {
				q := p
				q.Target, q.SharePct, q.EffPct, q.Primary = 0, 0, 0, false
				q.State = "draining"
				idx[k] = len(out)
				out = append(out, lbMergedPath{LBPathView: q, OldLinks: p.Links, OldUsers: p.Users, OldOnly: true})
				continue
			}
			r := &out[i]
			r.Links += p.Links
			r.Serving += p.Serving
			r.Users += p.Users
			r.DownMbit += p.DownMbit
			r.UpMbit += p.UpMbit
			r.DownMB += p.DownMB
			r.UpMB += p.UpMB
			r.OldLinks += p.Links
			r.OldUsers += p.Users
		}
		if old.Total != nil {
			t := old.Total
			tot.Links += t.Links
			tot.Serving += t.Serving
			tot.Users += t.Users
			tot.DownMbit += t.DownMbit
			tot.UpMbit += t.UpMbit
			tot.DownMB += t.DownMB
			tot.UpMB += t.UpMB
			tot.OldLinks, tot.OldUsers = t.Links, t.Users
			note.Links, note.Users, note.DownMbit, note.UpMbit = t.Links, t.Users, t.DownMbit, t.UpMbit
		}
	}
	if carry != nil {
		for _, c := range carry.Paths {
			if i, ok := idx[c.Local+">"+c.Remote]; ok {
				out[i].DownMB += c.DownMB
				out[i].UpMB += c.UpMB
			}
		}
		tot.DownMB += carry.DownMB
		tot.UpMB += carry.UpMB
	}
	for i := range out {
		out[i].DownMbit, out[i].UpMbit = round1(out[i].DownMbit), round1(out[i].UpMbit)
	}
	tot.DownMbit, tot.UpMbit = round1(tot.DownMbit), round1(tot.UpMbit)
	return out, &tot, note
}

// lbDrainWriter is the draining old process's side.
type lbDrainWriter struct {
	path  string
	since int64
}

// write publishes this (old) process's own rows.
func (w *lbDrainWriter) write(s engine.PoolStats, final bool) {
	if len(s.Paths) == 0 {
		return
	}
	d := lbDrainFile{PID: os.Getpid(), Updated: time.Now().Unix(), Until: zduDrainUntil.Load(),
		Since: w.since, Final: final, Paths: s.Paths, Total: s.PathTotal}
	if b, err := json.Marshal(d); err == nil {
		writeFileAtomicMode(w.path, b, runFileMode())
	}
}
