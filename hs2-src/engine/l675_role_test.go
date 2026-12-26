package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// l675: از rc15p27 هر دو سو همهٔ کلیدها را روشن می‌بینند. کلید هر سو در سوی دیگر باید بی‌اثر باشد، حتی وقتی
// شرط کارش برقرار است؛ هر مورد نخست در سوی خودش اثر می‌کند تا آزمون تهی نباشد.
func TestL675KeysKeepTheirRole(t *testing.T) {
	setL666(t, true) // با setL663
	setL650(t, true)
	setL669(t, true, time.Hour)
	setHedge3(t, true)
	o664, o668 := l664On.Load(), l668On.Load()
	t.Cleanup(func() { l664On.Store(o664); l668On.Store(o668) })
	l664On.Store(true)
	l668On.Store(false) // نشانهٔ قطع همیشه برقرار

	edge := func(iran bool) *mconnEdge {
		e := &mconnEdge{}
		e.b458MC.Store(&mConn{iran: iran})
		return e
	}
	// کلیدهای ایران
	for _, iran := range []bool{true, false} {
		if got := hasL666((&mConn{iran: iran}).l666MarkAvoid(nil)); got != iran {
			t.Errorf("EARLYLANE iran=%v: marked %v", iran, got)
		}
		q := edge(iran).l663Queue()
		if got := q.drop != nil; got != iran {
			t.Errorf("PICKPRIO iran=%v: queued by its rule %v", iran, got)
		}
		q.done()
	}
	if n := l663Norm.Load(); n != 0 {
		t.Fatalf("l663Norm %d", n)
	}
	// کلیدهای خارج: همان اتصال، یک بار خارج و یک بار ایران
	for _, iran := range []bool{false, true} {
		m, _, b := l650Conn()
		m.iran = iran
		m.mu.Lock()
		m.l650ReplyLocked()
		m.mu.Unlock()
		if got := m.primary.Load() == b; got == iran {
			t.Errorf("REPLYLIVE iran=%v: moved %v", iran, got)
		}
		b.l664NoteLocked()
		if b.l664Set == iran {
			t.Errorf("REPLYACK iran=%v: noted %v", iran, b.l664Set)
		}
		o := &mConn{iran: iran}
		o.mu.Lock()
		o.l669ArmLocked()
		armed := o.l669T != nil
		o.l669StopLocked()
		o.mu.Unlock()
		if armed == iran {
			t.Errorf("EXITORPHAN iran=%v: armed %v", iran, armed)
		}
	}
	// BADREC (l677): پاسخ RREC در خارج همیشه نادرست است
	setL677(t, true)
	for _, iran := range []bool{true, false} {
		m := &mConn{iran: iran}
		s := &msub{m: m, l677: l677Sub{asked: true}}
		if got := m.onRRescueAns(s, false, 0, 0); got != iran {
			t.Errorf("BADREC iran=%v: answer accepted %v", iran, got)
		}
	}
}

// TXSTUCK، HEARDMARK و SIGN حلقهٔ LinkManager‌اند (LinkManager.Run)؛ آن را تنها RunIran می‌سازد. بی حلقه نشانی
// گذاشته نمی‌شود و l668Cut در خارج هرگز درست نیست.
func TestL675LinkManagerOnlyIran(t *testing.T) {
	fs, err := filepath.Glob("*.go")
	if err != nil || len(fs) == 0 {
		t.Skip("no sources here")
	}
	n := 0
	for _, f := range fs {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		c := strings.Count(s, "NewLinkManager(") - strings.Count(s, "func NewLinkManager(") + strings.Count(s, "&LinkManager{") - strings.Count(s, "m := &LinkManager{")
		if c > 0 && f != "stream_iran.go" {
			t.Errorf("%s makes a LinkManager: check the l655, l662 and l668 keys on that side", f)
		}
		n += c
	}
	if n == 0 {
		t.Fatal("no LinkManager found: the test shows nothing")
	}
}
