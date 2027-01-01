package engine

import (
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tou"
)

// dir=auto by numbers (HS2_DIR_SCORE, on; 0 = the rule before: a cut path
// changes direction every directHold).
//
// A route may lose what the dialing side sends and nothing of the rest. Such a
// path is cut in reverse (the download loses) and cut in direct (the upload
// does), so "cut: turn around" turns it for ever. Here a cut is only the leave
// to try the other direction, and trying is not changing: dirTrialLinks links
// run the other way beside the others until both sides of both directions have
// been counted. A direction's number is the loss of its two sides weighed by
// the bytes the tunnel's users move each way (tou.Weights), from links of that
// direction only. The path changes when the other one is clearly better: at
// most dirRatio of the loss, and dirMargin points under it. A try that fails is
// repeated after 5, 10, 20, 40, then 60 minutes; and a direction last seen
// clearly worse than what is in use now rests the full hour.
//
// The exit counts the download itself. Iran tells what its links sent and
// resent (TouBlock.Up). From an Iran that does not, nothing is known of the
// upload and the rule before holds.

var (
	dirScore = os.Getenv("HS2_DIR_SCORE") != "0"
	dirUDP   = os.Getenv("HS2_DIR_UDP") == "1" // SetUDP

	dirTrialMin = 30 * time.Second
	dirTrialMax = 5 * time.Minute
	dirWin      = time.Minute
	dirGapMax   = time.Hour
	dirPeerWait = 30 * time.Second // a new path waits this long for Iran's first counts
)

const (
	dirNeed       = 200.0 // segments a side needs
	dirNeedBad    = 60.0  // ... to end a try that goes badly
	dirRatio      = 0.6
	dirMargin     = 2.0
	dirTrialLinks = 2
	dirDialFails  = 3 // failed dials that end a try
)

func init() {
	// for the lab: directHold in seconds, every other time in proportion
	if s, err := strconv.Atoi(os.Getenv("HS2_DIR_HOLD_S")); err == nil && s >= 10 && s <= 3600 {
		setDirHold(time.Duration(s) * time.Second)
	}
}

func setDirHold(d time.Duration) {
	directHold, dirTrialMax, dirGapMax, dirTrialMin, dirWin = d, d, 12*d, d/10, d/5
}

// ---- Iran: what its plain links sent, by path and direction --------------------

type dirUpCount struct {
	mu sync.Mutex
	id int64
	m  map[string][4]uint64
}

var dirUp = dirUpCount{id: time.Now().UnixMilli()}

func (u *dirUpCount) add(path string, direct bool, segs, resent uint64) {
	i := 0
	if direct {
		i = 2
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.m == nil {
		u.m = map[string][4]uint64{}
	}
	c, ok := u.m[path]
	if !ok && len(u.m) >= 128 {
		return
	}
	c[i] += segs
	c[i+1] += resent
	u.m[path] = c
}

// DirUpCounts is TouBlock's Up and UpID.
func DirUpCounts() (map[string][4]uint64, int64) {
	dirUp.mu.Lock()
	defer dirUp.mu.Unlock()
	out := make(map[string][4]uint64, len(dirUp.m))
	for k, c := range dirUp.m {
		out[k] = c
	}
	return out, dirUp.id
}

// ---- exit ------------------------------------------------------------------------

// dirAuto is what the exit knows of one auto path. Guarded by DirectHub.mu.
type dirAuto struct {
	born     time.Time
	win      [2][2]tou.Win // direction (0 reverse, 1 direct), side (0 what the exit sends)
	bytes    [2]float64
	bytesAt  time.Time
	links    [2]int // live by direction, at the last Count
	given    int    // dials of the try since then
	turned   int    // links closed for the try
	spared   int    // links dialed beside the others for it
	trial    bool
	trialAt  time.Time
	dialBad  int
	next     time.Time // no try before
	gap      time.Duration
	mem      dirNum // the direction not in use, at the end of its last try or use
	memAt    time.Time
	last     [2]dirNum // each direction's last known number, for the status only
	lastAt   [2]time.Time
	why      string
	whyAt    time.Time
	switches int
	trials   int
}

// dirNum is one direction's loss: weighed, and by side (-1: not known).
type dirNum struct {
	score float64
	side  [2]float64
	n     [2]float64
}

func (n dirNum) String() string {
	if n.score < 0 {
		return "not known"
	}
	f := func(x float64) string {
		if x < 0 {
			return "?"
		}
		return fmt.Sprintf("%.1f", x)
	}
	return fmt.Sprintf("%.1f%% (download %s, upload %s)", n.score, f(n.side[0]), f(n.side[1]))
}

// num weighs a direction's sides. need: segments each must have; loose: a side
// that carries little may miss.
func (a *dirAuto) num(now time.Time, dir int, need float64, loose bool) dirNum {
	r := dirNum{score: -1}
	w := tou.Weights(a.bytes[0], a.bytes[1])
	var sum, ws float64
	for i := range r.side {
		r.side[i], r.n[i] = a.win[dir][i].Loss(now, dirWin, need)
		if r.n[i] < need {
			r.side[i] = -1
			if !loose || w[i] > 0.3 {
				ws = -1e9
			}
			continue
		}
		sum += w[i] * r.side[i]
		ws += w[i]
	}
	if ws > 0 {
		r.score = sum / ws
	}
	return r
}

// count says how far a direction without a number is.
func (n dirNum) count() string {
	if n.score >= 0 {
		return n.String()
	}
	return fmt.Sprintf("%.0f of %.0f packets", min(n.n[0], n.n[1], dirNeed), dirNeed)
}

func clearlyBetter(a, b float64) bool {
	return a >= 0 && b >= 0 && a <= b*dirRatio && b-a >= dirMargin
}

func dirIdx(direct bool) int {
	if direct {
		return 1
	}
	return 0
}

func dirWord(direct bool) string {
	if direct {
		return DirDirect
	}
	return DirReverse
}

func (p *directPath) autoState(now time.Time) *dirAuto {
	if p.a == nil {
		p.a = &dirAuto{born: now, gap: directHold, mem: dirNum{score: -1}}
	}
	return p.a
}

// Scored: some path is on auto and decided by numbers: Count wants calls.
func (h *DirectHub) Scored() bool {
	if h == nil || !dirScore {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range h.m {
		if p.want == DirAuto {
			return true
		}
	}
	return false
}

// Count takes the exit's live links (LB.LinkCounts), every 2 s.
func (h *DirectHub) Count(ls []LinkCount) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	for _, p := range h.m {
		if p.want == DirAuto {
			a := p.autoState(now)
			a.links, a.given = [2]int{}, 0
			if now.Sub(a.bytesAt) > winBytes*dirWin {
				a.bytes[0], a.bytes[1], a.bytesAt = a.bytes[0]/2, a.bytes[1]/2, now
			}
		}
	}
	next := make(map[any]LinkCount, len(ls))
	var down, up uint64
	for _, c := range ls {
		next[c.Link] = c
		o, had := h.last[c.Link]
		if had && c.Down >= o.Down && c.Up >= o.Up {
			down, up = down+c.Down-o.Down, up+c.Up-o.Up
		}
		p := h.m[c.Key]
		if c.UDP || p == nil || p.want != DirAuto {
			continue // (the carrier's loss is not the path's)
		}
		d := dirIdx(c.Direct)
		p.a.links[d]++
		if had && c.Segs >= o.Segs && c.Resent >= o.Resent {
			p.a.win[d][0].Add(now, dirWin, float64(c.Segs-o.Segs), float64(c.Resent-o.Resent))
		}
	}
	h.last = next
	for _, p := range h.m {
		if p.want == DirAuto {
			for d := range 2 {
				if n := p.a.num(now, d, dirNeed, true); n.score >= 0 {
					p.a.last[d], p.a.lastAt[d] = n, now
				}
			}
		}
	}
	// the whole tunnel's users weigh, not this path's: a cut path has lost its
	// downloads to the others, and what is left on it is not what it would carry
	for _, p := range h.m {
		if p.want == DirAuto {
			p.a.bytes[0] += float64(down)
			p.a.bytes[1] += float64(up)
		}
	}
}

const winBytes = 5

// PeerUp takes Iran's counts (TouBlock.Up, UpID).
func (h *DirectHub) PeerUp(up map[string][4]uint64, id int64) {
	if h == nil || id == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	same := id == h.upID
	h.upID, h.upAt = id, now
	next := make(map[string][4]uint64, len(up))
	for k, c := range up {
		if len(next) >= 128 {
			break
		}
		i, e := pathIPs(k)
		k = e + ">" + i
		next[k] = c
		o, had := h.up[k]
		p := h.m[k]
		if !same || !had || p == nil || p.want != DirAuto {
			continue
		}
		a := p.autoState(now)
		for d := range 2 {
			n, b := c[2*d], c[2*d+1]
			if n >= o[2*d] && b >= o[2*d+1] {
				a.win[d][1].Add(now, dirWin, float64(n-o[2*d]), float64(b-o[2*d+1]))
			}
		}
	}
	h.up = next
}

// scoredLocked: the path's direction goes by numbers. wait: not known yet.
func (h *DirectHub) scoredLocked(p *directPath, now time.Time) (yes, wait bool) {
	if !dirScore {
		return false, false
	}
	if !h.upAt.IsZero() && now.Sub(h.upAt) < 2*time.Minute {
		return true, false
	}
	return false, now.Sub(p.autoState(now).born) < dirPeerWait
}

// stepLocked is one look at an auto path: begin a try, end one, change.
func (h *DirectHub) stepLocked(k string, p *directPath, cut bool, now time.Time) {
	a := p.autoState(now)
	cur, oth := dirIdx(p.direct), dirIdx(!p.direct)
	if !a.trial {
		if !cut || len(p.q) == 0 && !p.direct || now.Before(a.next) || now.Sub(p.since) < directHold {
			return
		}
		mine := a.num(now, cur, dirNeed, true)
		a.trial, a.trialAt, a.dialBad, a.turned, a.spared, a.given = true, now, 0, 0, 0, 0
		a.win[oth] = [2]tou.Win{}
		a.trials++
		h.sayLocked(k, a, now, fmt.Sprintf("%s loses %v: trying %s with %d links", dirWord(p.direct), mine, dirWord(!p.direct), dirTrialLinks))
		return
	}
	el := now.Sub(a.trialAt)
	over := el >= dirTrialMax
	mine, other := a.num(now, cur, dirNeed, over), a.num(now, oth, dirNeed, over)
	early := a.num(now, oth, dirNeedBad, false)
	switch {
	case a.dialBad >= dirDialFails:
		h.endTrial(k, p, now, dirNum{score: -1}, fmt.Sprintf("%s cannot be dialed", dirWord(!p.direct)))
	case early.score >= 0 && mine.score >= 0 && early.score >= mine.score*1.2+dirMargin:
		h.endTrial(k, p, now, early, fmt.Sprintf("%s loses %v, %s %v", dirWord(!p.direct), early, dirWord(p.direct), mine))
	case el < dirTrialMin:
	case mine.score >= 0 && other.score >= 0:
		if clearlyBetter(other.score, mine.score) {
			why := fmt.Sprintf("%s loses %v, %s %v", dirWord(p.direct), mine, dirWord(!p.direct), other)
			h.flipLocked(k, p, now, why)
			a.mem, a.memAt = mine, now // of the direction left behind
			return
		}
		h.endTrial(k, p, now, other, fmt.Sprintf("%s loses %v, %s %v: not clearly better", dirWord(!p.direct), other, dirWord(p.direct), mine))
	case over:
		h.endTrial(k, p, now, other, fmt.Sprintf("too little traffic to tell (%s %s, %s %s)", dirWord(p.direct), mine.count(), dirWord(!p.direct), other.count()))
	}
}

func (h *DirectHub) endTrial(k string, p *directPath, now time.Time, other dirNum, why string) {
	a := p.a
	a.trial, a.given = false, 0
	a.next = now.Add(a.gap)
	a.mem, a.memAt = other, now
	h.sayLocked(k, a, now, fmt.Sprintf("stays %s: %s; next try after %d min at the earliest", dirWord(p.direct), why, int(a.gap.Minutes()+0.5)))
	a.gap = min(2*a.gap, dirGapMax)
}

func (h *DirectHub) sayLocked(k string, a *dirAuto, now time.Time, why string) {
	a.why, a.whyAt = why, now
	h.logf("lb direct: path %s: auto: %s", k, why)
}

// flipped resets what belongs to a try after any change of direction.
func (a *dirAuto) flipped(now time.Time, why string) {
	if a == nil {
		return
	}
	a.trial, a.given, a.dialBad = false, 0, 0
	a.gap, a.next = directHold, now.Add(directHold)
	a.mem = dirNum{score: -1}
	a.switches++
	a.why, a.whyAt = why, now
}

// Turn says how an idle link of the path should run; ok false: leave it.
func (h *DirectHub) Turn(local, remote string, cut bool) (direct, ok bool) {
	use := h.use(local, remote, cut, false)
	h.mu.Lock()
	defer h.mu.Unlock()
	_, p := h.pathLocked(local, remote)
	if p == nil || p.want != DirAuto || p.a == nil || !p.a.trial {
		return use, true
	}
	a := p.a
	if a.links[dirIdx(!p.direct)]+a.given < dirTrialLinks && a.turned < 2*dirTrialLinks {
		return !p.direct, true
	}
	return false, false
}

// Turned: an idle link of the path was closed for Turn. Lacks: a try still
// waits for its links and no idle one was there: a busy path needs a dial
// beside them. Each is asked for at most 2*dirTrialLinks times a try.
func (h *DirectHub) Turned(local, remote string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, p := h.pathLocked(local, remote); p != nil && p.a != nil && p.a.trial {
		p.a.turned++
	}
}

func (h *DirectHub) Lacks() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range h.m {
		if a := p.a; a != nil && a.trial && a.links[dirIdx(!p.direct)]+a.given < dirTrialLinks && a.spared < 2*dirTrialLinks {
			a.spared++
			return true
		}
	}
	return false
}

// Current is the direction the path's numbers belong to (known false: not auto).
func (h *DirectHub) Current(local, remote string) (direct, known bool) {
	if h == nil {
		return false, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_, p := h.pathLocked(local, remote)
	if p == nil {
		return false, false
	}
	if p.want != DirAuto {
		if d, on := h.fallLocked(local, remote); on {
			return d, true
		}
		return p.want == DirDirect, true
	}
	return p.direct, true
}

// Info describes an auto path for the status ("" = not auto, or nothing known).
func (h *DirectHub) Info(local, remote string) string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_, p := h.pathLocked(local, remote)
	if p != nil && p.want == DirSplit {
		return p.splitInfo(h.now())
	}
	if p == nil || p.want != DirAuto || p.a == nil {
		return ""
	}
	now, a := h.now(), p.a
	if yes, wait := h.scoredLocked(p, now); wait {
		return fmt.Sprintf("auto: %s; measuring: waiting for the Iran side's first counts, %d s left", dirWord(p.direct), secsLeft(dirPeerWait-now.Sub(a.born)))
	} else if !yes {
		return "auto: " + dirWord(p.direct) + "; the Iran side does not tell its loss: by cuts only"
	}
	num := [2]dirNum{a.num(now, 0, dirNeed, true), a.num(now, 1, dirNeed, true)}
	old := ""
	if o := dirIdx(!p.direct); num[o].score < 0 && a.mem.score >= 0 {
		num[o] = a.mem
		old = fmt.Sprintf(" [%d min ago]", int(now.Sub(a.memAt).Minutes()))
	}
	if p.udp {
		return fmt.Sprintf("auto: %s; its links run over UDP, where the direction has no part: no try until they are back on TCP; changes %d, tries %d", dirWord(p.direct), a.switches, a.trials)
	}
	say := [2]string{}
	for d := range say {
		switch {
		case num[d].score >= 0:
			say[d] = "loses " + num[d].String()
			if d == dirIdx(!p.direct) {
				say[d] += old
			}
		case d == dirIdx(!p.direct) && !a.trial:
			say[d] = "not measured (tried only while the path is cut)"
		default:
			say[d] = "measuring, " + num[d].count() + " so far"
		}
		if l := a.last[d]; num[d].score < 0 && !a.lastAt[d].IsZero() {
			say[d] += fmt.Sprintf(", last known %v [%d min ago]", l, int(now.Sub(a.lastAt[d]).Minutes()))
		}
	}
	s := fmt.Sprintf("auto: %s; reverse %s, direct %s; changes %d, tries %d", dirWord(p.direct), say[0], say[1], a.switches, a.trials)
	if a.trial {
		s += fmt.Sprintf("; a try runs, at most %d s left", secsLeft(dirTrialMax-now.Sub(a.trialAt)))
	}
	if a.why != "" {
		s += fmt.Sprintf("; %s %s", a.whyAt.Format("15:04:05"), a.why)
	}
	return s
}

func secsLeft(d time.Duration) int { return int(max(0, d).Seconds() + 0.5) }

// Infos is Info of every auto path, keyed as Iran names them.
func (h *DirectHub) Infos() map[string]string {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	var ks []string
	for k, p := range h.m {
		if (p.want == DirAuto || p.want == DirSplit) && len(ks) < 32 {
			ks = append(ks, k)
		}
	}
	h.mu.Unlock()
	out := map[string]string{}
	for _, k := range ks {
		e, i := pathIPs(k)
		if s := h.Info(e, i); s != "" {
			out[i+">"+e] = s
		}
	}
	return out
}

// Directions of the auto paths, for the next process (true: direct).
func (h *DirectHub) Directions() map[string]bool {
	if h == nil || !dirScore {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]bool{}
	for k, p := range h.m {
		if p.want == DirAuto {
			out[k] = p.direct
		}
	}
	return out
}

// Restore gives a new hub the directions its predecessor had: a handover is no
// reason to learn a bad direction again.
func (h *DirectHub) Restore(d map[string]bool) {
	if !dirScore {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.kept = map[string]bool{}
	for k, v := range d {
		if v && len(h.kept) < directMaxHub {
			h.kept[k] = true
		}
	}
}

// SetUDP tells the hub which paths run inside a UDP carrier. There Kharej
// always dials and only a warm link or two is left on TCP: a try would find
// nothing to count. None begins, one that runs ends, and once the path is back
// on TCP everything is measured anew. HS2_DIR_UDP=1; default off since rc15p32r3 (stage 38: more new v6
// connections after the path went to UDP).
func (h *DirectHub) SetUDP(m map[LBPath]bool) {
	if h == nil || !dirUDP {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	for x, udp := range m {
		k, p := h.pathLocked(x.Local, x.Remote)
		if p == nil || p.udp == udp {
			continue
		}
		p.udp = udp
		if p.want != DirAuto {
			continue
		}
		a := p.autoState(now)
		switch {
		case udp && a.trial:
			h.sayLocked(k, a, now, fmt.Sprintf("stays %s: the links go over UDP now, the try ends", dirWord(p.direct)))
		case !udp:
			h.sayLocked(k, a, now, "the links are back on TCP: measuring anew")
		}
		a.trial, a.given, a.dialBad = false, 0, 0
		a.win = [2][2]tou.Win{}
		a.last, a.lastAt = [2]dirNum{}, [2]time.Time{}
		a.mem, a.gap, a.next = dirNum{score: -1}, directHold, time.Time{}
	}
}
