package main

import (
	"encoding/json"
	"flag"
	"io"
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

func (l *swapLab) portsRun(sec int, know bool) {
	l.t.Helper()
	for range sec {
		l.now = l.now.Add(time.Second)
		l.m.exitGot(&engine.TouBlock{Want: l.want, Auto3: true, MaxPairs: l.peer, Ports: know})
		for _, p := range l.m.allLocked() {
			b, _ := json.Marshal(tou.Status{Name: touTun(p), State: "up", Usable: true, MTUOK: true, CanPorts: p.Proto == "", UpdatedMs: l.now.UnixMilli()})
			os.WriteFile(filepath.Join(touStatusDir, touTun(p)+".json"), b, 0o600)
		}
		l.m.exitTick(l.t.Context(), l.cfg, l.now)
	}
}

func fileText(f string) string { b, _ := os.ReadFile(f); return string(b) }

// The port list may change as it likes: a GRE carrier's entry, which its
// process runs by, stays byte for byte, and a UDP carrier's own stays while its
// port is still in the list.
func TestPortsChangeTouchesNoCarrier(t *testing.T) {
	for _, peer := range []int{touPairsMax, 0} { // 0: an Iran side without spare carriers
		for _, via := range []string{"gre", "udp", "auto"} {
			l := newSwapLab(t, []string{k1, k2}, []string{"192.0.2.2", "192.0.2.3"}, lbUDPListen{Port: 7000, GRE: true}, via)
			l.peer = peer
			l.portsRun(5, peer > 0)
			gre, pairs := fileText(touGREConf(l.m.conf)), slices.Clone(l.m.st.Pairs)
			if via != "udp" && !strings.Contains(gre, `"proto": "gre"`) {
				t.Fatal(gre)
			}
			for _, x := range [][]int{{7000, 7001}, {7002, 7000, 7003}, {7000}, {7003, 7002, 7000}} {
				l.cfg.LB.UDPListen.Port, l.cfg.LB.UDPListen.Ports = x[0], x[1:]
				l.portsRun(40, peer > 0)
				if len(l.m.st.Spare) != 0 || len(l.m.st.Pairs) != len(pairs) {
					t.Fatal(via, x, l.logs)
				}
				for i, p := range l.m.st.Pairs {
					if p.UDP != pairs[i].UDP || p.KIn != pairs[i].KIn || p.IIn != pairs[i].IIn {
						t.Fatalf("%s %v: %+v", via, x, p)
					}
				}
				if g := fileText(touGREConf(l.m.conf)); g != gre {
					t.Fatal(via, x, "the GRE carriers' file changed")
				}
				if via == "gre" {
					continue
				}
				c, _, err := tou.LoadConfig(l.m.conf)
				if via == "udp" && peer > 0 && err == nil && len(c.Paths[0].AltPorts) != len(x)-1 || peer == 0 && strings.Contains(fileText(l.m.conf), "alt_ports") {
					t.Fatal(via, x, fileText(l.m.conf))
				}
			}
			// the UDP carriers' own port is taken out: GRE still untouched
			l.cfg.LB.UDPListen.Port, l.cfg.LB.UDPListen.Ports = 7003, []int{7004}
			l.portsRun(60, peer > 0)
			if fileText(touGREConf(l.m.conf)) != gre {
				t.Fatal("the GRE carriers' file changed")
			}
			for _, p := range l.m.st.Pairs {
				if p.Proto == "" && !strings.HasSuffix(p.UDP, ":7003") {
					t.Fatalf("%+v %v", p, l.logs)
				}
			}
		}
	}
}

// A new hs2 process on Kharej keeps the ports before Iran has spoken again.
func TestPortsKeptOverRestart(t *testing.T) {
	l := newSwapLab(t, []string{k1}, []string{"192.0.2.2"}, lbUDPListen{Port: 7000, Ports: []int{7001}}, "udp")
	l.portsRun(5, true)
	f := fileText(l.m.conf)
	if !strings.Contains(f, "alt_ports") || !slices.Equal(l.m.exitBlockAll().UDPPorts, []int{7000, 7001}) {
		t.Fatal(f)
	}
	l.m.st, l.m.run = loadTouState(l.m.state), map[string]*touRun{}
	l.m.peerKnown, l.m.peerPorts = false, false
	l.now = l.now.Add(time.Second)
	tou10Status(t, l.m.st.Pairs[0], "up", l.now)
	b, _ := json.Marshal(tou.Status{State: "up", Usable: true, CanPorts: true, UpdatedMs: l.now.UnixMilli()})
	os.WriteFile(filepath.Join(touStatusDir, touTun(l.m.st.Pairs[0])+".json"), b, 0o600)
	l.m.exitTick(t.Context(), l.cfg, l.now)
	if fileText(l.m.conf) != f {
		t.Fatal("the ports went away", fileText(l.m.conf))
	}
}

func TestPortsCommand(t *testing.T) {
	var l portList
	fs := flag.NewFlagSet("x", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Var(&l, "port", "")
	if fs.Parse([]string{"--port", "7000, 7001,7002"}) != nil || !slices.Equal(l, []int{7000, 7001, 7002}) || l.String() != "7000,7001,7002" {
		t.Fatal(l)
	}
	for _, s := range []string{"", "x", "0", "70000", "1,,2"} {
		if fs.Parse([]string{"--port=" + s}) == nil {
			t.Error("accepted", s)
		}
	}
	for _, c := range []struct {
		u  lbUDPListen
		ok bool
	}{{lbUDPListen{Port: 1}, true}, {lbUDPListen{Port: 1, Ports: []int{2}}, true}, {lbUDPListen{Port: 1, Ports: []int{1}}, false}, {lbUDPListen{Port: 1, Ports: []int{0}}, false},
		{lbUDPListen{Port: 1, Ports: []int{2, 3, 4, 5, 6, 7, 8, 9}}, false}} {
		if (c.u.checkPorts() == nil) != c.ok {
			t.Errorf("%+v", c)
		}
	}
	// one port is written as before
	b, _ := json.Marshal(lbUDPListen{Port: 7000})
	if string(b) != `{"port":7000}` {
		t.Fatal(string(b))
	}
	if g := goodPorts([]int{7000, 7001}); !reflect.DeepEqual(g, []int{7000, 7001}) || goodPorts([]int{7000, 0}) != nil || goodPorts([]int{7000}) != nil {
		t.Fatal(g)
	}
}
