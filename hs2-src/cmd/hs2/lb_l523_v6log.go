package main

import (
	"fmt"
	"log"
	"math"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
)

// l523 V6SHARE observability (HS2_L523_V6LOG, default on, =0 off; log and
// status only, no behaviour or wire change).
//
// prod-1209e: HS2_L508_V6SHARE (lb_l508_v6share.go) printed nothing, so its
// effect could not be proven. Every status write now groups the lb path rows
// by Iran address (this side's IP on the Iran server, the other side's on the
// Kharej server) and family, and puts configured share vs actual (users,
// links, and on the edge the new connections placed over the view window)
// into the status JSON ("v6share"); a log line follows every 60 s when the
// rounded figures changed.

var v6logOn = os.Getenv("HS2_L523_V6LOG") != "0"

// v6ShareFam is one family's (or one address's) share, percent.
type v6ShareFam struct {
	TargetPct float64  `json:"target_pct"` // configured share of the links (lb paths' share_pct)
	UsersPct  float64  `json:"users_pct"`  // its share of the user connections on lb paths now
	LinksPct  float64  `json:"links_pct"`  // its share of the live links
	NewPct    *float64 `json:"new_pct,omitempty"`
	Users     int      `json:"users"`
	Links     int      `json:"links"`
}

type v6ShareIP struct {
	IP  string `json:"ip"`
	Fam string `json:"fam"` // v4 | v6
	v6ShareFam
}

type v6ShareView struct {
	On  bool        `json:"v6share_on"` // HS2_L508_V6SHARE
	V4  v6ShareFam  `json:"v4"`
	V6  v6ShareFam  `json:"v6"`
	IPs []v6ShareIP `json:"iran_ips"`
}

func v6Fam(ip string) string {
	if i := strings.IndexByte(ip, ','); i >= 0 {
		ip = ip[:i]
	}
	if p := net.ParseIP(strings.TrimSpace(ip)); p != nil && p.To4() == nil {
		return "v6"
	}
	return "v4"
}

// v6ShareOf groups rows by Iran address; nil when off or no rows.
func v6ShareOf(rows []engine.LBPathView, iranSide bool) *v6ShareView {
	if !v6logOn || len(rows) == 0 {
		return nil
	}
	type acc struct {
		share       float64
		users, link int
		newp        float64
		hasNew      bool
	}
	by := map[string]*acc{}
	var order []string
	var sAll float64
	var uAll, lAll int
	anyNew := false
	for _, r := range rows {
		ip := r.Remote
		if iranSide {
			ip = r.Local
		}
		if ip == "" {
			ip = "*"
		}
		a := by[ip]
		if a == nil {
			a = &acc{}
			by[ip] = a
			order = append(order, ip)
		}
		a.share += r.SharePct
		a.users += r.Users
		a.link += r.Links
		if r.NewPct != nil {
			a.newp += *r.NewPct
			a.hasNew, anyNew = true, true
		}
		sAll += r.SharePct
		uAll += r.Users
		lAll += r.Links
	}
	pct := func(x, all float64) float64 {
		if all <= 0 {
			return 0
		}
		return math.Round(1000*x/all) / 10
	}
	v := &v6ShareView{On: l508V6Share()}
	fams := map[string]*v6ShareFam{"v4": &v.V4, "v6": &v.V6}
	famNew := map[string]float64{}
	sort.Strings(order)
	for _, ip := range order {
		a := by[ip]
		row := v6ShareIP{IP: ip, Fam: v6Fam(ip)}
		row.TargetPct, row.UsersPct, row.LinksPct = pct(a.share, sAll), pct(float64(a.users), float64(uAll)), pct(float64(a.link), float64(lAll))
		row.Users, row.Links = a.users, a.link
		if a.hasNew {
			n := math.Round(10*a.newp) / 10
			row.NewPct = &n
		}
		f := fams[row.Fam]
		f.TargetPct += a.share
		f.Users += a.users
		f.Links += a.link
		famNew[row.Fam] += a.newp
		v.IPs = append(v.IPs, row)
	}
	for k, f := range fams {
		f.TargetPct = pct(f.TargetPct, sAll)
		f.UsersPct, f.LinksPct = pct(float64(f.Users), float64(uAll)), pct(float64(f.Links), float64(lAll))
		if anyNew {
			n := math.Round(10*famNew[k]) / 10
			f.NewPct = &n
		}
	}
	return v
}

func (f v6ShareFam) short() string {
	s := fmt.Sprintf("t%.0f/u%.0f/l%.0f", f.TargetPct, f.UsersPct, f.LinksPct)
	if f.NewPct != nil {
		s += fmt.Sprintf("/n%.0f", *f.NewPct)
	}
	return s
}

// line: the log line's text (rounded figures; equal text = no change).
func (v *v6ShareView) line() string {
	if v == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "l523 v6share (HS2_L508_V6SHARE on=%v; %% target/users/links/new): v4 %s · v6 %s · iran ips:", v.On, v.V4.short(), v.V6.short())
	for i, r := range v.IPs {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, " %s %s", r.IP, r.short())
	}
	return b.String()
}

// v6shareLog writes the line at most every v6logEvery, only on change.
type v6shareLog struct {
	mu   sync.Mutex
	at   time.Time
	last string
	logf func(string, ...any)
}

var v6logEvery = 60 * time.Second

var v6log = &v6shareLog{logf: log.Printf}

func (l *v6shareLog) note(v *v6ShareView, now time.Time) {
	if v == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.at.IsZero() && now.Sub(l.at) < v6logEvery {
		return
	}
	s := v.line()
	l.at = now
	if s == l.last {
		return
	}
	l.last = s
	l.logf("%s", s)
}
