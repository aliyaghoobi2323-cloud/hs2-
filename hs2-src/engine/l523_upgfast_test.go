package engine

import (
	"net"
	"testing"
	"time"

	"github.com/xtaci/smux"
)

type l523FakeStream struct{ fin bool }

func (f *l523FakeStream) Read([]byte) (int, error)  { return 0, nil }
func (f *l523FakeStream) Write([]byte) (int, error) { return 0, nil }
func (f *l523FakeStream) Close() error              { return nil }
func (f *l523FakeStream) PeerFin() bool             { return f.fin }

// l523Case: an Iran conn in the handshake, its raw first sub alive, and a
// handshake sub s that the peer FINed (fin) after age, received or not.
func l523Case(fin, recv bool, age time.Duration) (*mConn, *msub) {
	m := &mConn{iran: true, handshaking: true}
	m.raw1 = &msub{m: m}
	s := &msub{m: m, idx: 1, rw: &mconnSub{stream: &l523FakeStream{fin: fin}}}
	j := monoNano(time.Now().Add(-age))
	s.lastRecv.Store(j)
	s.l485Join = j
	if recv {
		s.lastRecv.Store(j + int64(time.Millisecond))
	}
	return m, s
}

func setL523(t *testing.T, on bool) {
	old := l523UpgFast.Load()
	l523UpgFast.Store(on)
	t.Cleanup(func() { l523UpgFast.Store(old) })
}

func TestL523RefusedKeyOffCountsOnly(t *testing.T) {
	setUpgSafe(t, true)
	setL523(t, false)
	s0, n0 := l523Stat.seen.Load(), l523Stat.noconn.Load()
	m, s := l523Case(true, false, 200*time.Millisecond)
	m.mu.Lock()
	got := m.l523RefusedLocked(s)
	m.mu.Unlock()
	if got {
		t.Fatal("key off: must not end the conn")
	}
	if l523Stat.seen.Load() != s0+1 || l523Stat.noconn.Load() != n0 {
		t.Fatalf("seen %d->%d noconn %d->%d", s0, l523Stat.seen.Load(), n0, l523Stat.noconn.Load())
	}
}

func TestL523RefusedKeyOnEnds(t *testing.T) {
	setUpgSafe(t, true)
	setL523(t, true)
	n0 := l523Stat.noconn.Load()
	m, s := l523Case(true, false, 200*time.Millisecond)
	m.mu.Lock()
	got := m.l523RefusedLocked(s)
	m.mu.Unlock()
	if !got || l523Stat.noconn.Load() != n0+1 {
		t.Fatalf("key on: got %v noconn %d->%d", got, n0, l523Stat.noconn.Load())
	}
	if errL523UpgNoConn.Error() != "mconn: upgsafe: peer has no conn" {
		t.Fatal(errL523UpgNoConn)
	}
}

// Not a refusal: the peer sent something, no FIN (dead link / local close),
// too old, the raw sub dead or the dying sub itself, the exit side, upgsafe off.
func TestL523NotRefusal(t *testing.T) {
	setUpgSafe(t, true)
	setL523(t, true)
	cases := map[string]func() (*mConn, *msub){
		"received": func() (*mConn, *msub) { return l523Case(true, true, 200*time.Millisecond) },
		"nofin":    func() (*mConn, *msub) { return l523Case(false, false, 200*time.Millisecond) },
		"old":      func() (*mConn, *msub) { return l523Case(true, false, 5*time.Second) },
		"raw1dead": func() (*mConn, *msub) {
			m, s := l523Case(true, false, 200*time.Millisecond)
			m.raw1.dead = true
			return m, s
		},
		"israw1": func() (*mConn, *msub) {
			m, s := l523Case(true, false, 200*time.Millisecond)
			m.raw1 = s
			return m, s
		},
		"exit": func() (*mConn, *msub) {
			m, s := l523Case(true, false, 200*time.Millisecond)
			m.iran = false
			return m, s
		},
		"closing": func() (*mConn, *msub) {
			m, s := l523Case(true, false, 200*time.Millisecond)
			m.closing = true
			return m, s
		},
		"oldpeer": func() (*mConn, *msub) {
			m, s := l523Case(true, false, 200*time.Millisecond)
			m.upgOld = true
			return m, s
		},
	}
	for name, mk := range cases {
		s0 := l523Stat.seen.Load()
		m, s := mk()
		m.mu.Lock()
		got := m.l523RefusedLocked(s)
		m.mu.Unlock()
		if got || l523Stat.seen.Load() != s0 {
			t.Errorf("%s: got %v seen %d->%d", name, got, s0, l523Stat.seen.Load())
		}
	}
}

// PeerFin on real smux streams: the peer's Close is a FIN on a live session;
// a dead session is not.
func TestL523SmuxPeerFin(t *testing.T) {
	a, b := net.Pipe()
	sa, err := smux.Client(a, nil)
	if err != nil {
		t.Fatal(err)
	}
	sb, err := smux.Server(b, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sa.Close()
	defer sb.Close()
	st, err := sa.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	go st.Write([]byte{1})
	pst, err := sb.AcceptStream()
	if err != nil {
		t.Fatal(err)
	}
	if st.PeerFin() {
		t.Fatal("PeerFin before any close")
	}
	pst.Close()
	mWaitFor(t, "the FIN", 2*time.Second, func() bool { return st.PeerFin() })
	if !l523PeerFin(&mconnSub{stream: st}) {
		t.Fatal("l523PeerFin through mconnSub")
	}
	sa.Close()
	if st.PeerFin() {
		t.Fatal("a closed session is not a peer FIN")
	}
}

func TestL523CallDivSnap(t *testing.T) {
	old := l517Div.Load()
	t.Cleanup(func() { l517Div.Store(old) })
	l517Div.Store(true)
	m0 := l517Stat.marks.Load()
	l517Stat.marks.Add(2)
	if c := L517CallDivObserved(); !c.On || c.Marks != m0+2 {
		t.Fatalf("%+v", c)
	}
	if l := memLogLine(); !containsStr(l, " · l517 div marks ") {
		t.Fatalf("mem line without l517: %q", l)
	}
	l517Div.Store(false)
	if L517CallDivObserved().On {
		t.Fatal("on with the key off")
	}
}

func containsStr(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
