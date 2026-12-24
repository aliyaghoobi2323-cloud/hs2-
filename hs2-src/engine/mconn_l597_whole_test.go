package engine

import (
	"bytes"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/xtaci/smux"
)

// قاعدهٔ سخت l597: هیچ خواننده‌ای (کاربر یا مقصد) دادهٔ ناقص را با پایان تمیز
// (io.EOF) نمی‌گیرد. هر زیراتصال نشست واقعی smux خودش را دارد و نشست در لحظه‌ای
// تصادفی از یک سو، سوی دیگر یا هر دو می‌میرد. یا همهٔ بایت‌ها و سپس EOF، یا خطا.

type l597Net struct {
	exit *mConn
	raw  bool
	mu   sync.Mutex
	dead bool // دیگر لینکی باز نمی‌شود
	n    int
	sess [][2]*smux.Session // ایران، خارج
}

func (n *l597Net) open(p mPlane, avoid []any) (mSub, any, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.dead {
		return nil, nil, errMConnNoLink
	}
	a, b := net.Pipe()
	cs, err := smux.Client(a, newSmuxConfig())
	if err != nil {
		return nil, nil, err
	}
	ss, err := smux.Server(b, newSmuxConfig())
	if err != nil {
		return nil, nil, err
	}
	st, err := cs.OpenStream()
	if err != nil {
		return nil, nil, err
	}
	key := n.n
	n.n++
	n.sess = append(n.sess, [2]*smux.Session{cs, ss})
	role := byte(mconnRoleJoin)
	if key == 0 {
		role = mconnRoleFirst
		if n.raw {
			role = mconnRoleFirstRaw
		}
	}
	go func() {
		es, err := ss.AcceptStream()
		if err == nil {
			_, err = io.ReadFull(es, make([]byte, 1))
		}
		if err == nil {
			n.exit.attach(es, role)
		}
	}()
	if _, err := st.Write([]byte{role}); err != nil { // جای سرآیند زیراتصال
		return nil, nil, err
	}
	return smuxSub{Stream: st, raw: role == mconnRoleFirstRaw}, key, nil
}

// kill: side 0 ایران، 1 خارج، 2 هر دو؛ همهٔ نشست‌های کنونی.
func (n *l597Net) kill(side int, last bool) {
	n.mu.Lock()
	ss := append([][2]*smux.Session(nil), n.sess...)
	n.dead = n.dead || last
	n.mu.Unlock()
	for _, s := range ss {
		if side != 1 {
			s[0].Close()
		}
		if side != 0 {
			s[1].Close()
		}
	}
}

func TestL597NoCleanTruncation(t *testing.T) {
	const seeds = 96
	for _, c := range []struct {
		name     string
		on, sess bool // LINKDEAD، SESSERR
	}{{"old smux", false, false}, {"off", false, true}, {"on", true, true}} {
		on := c.on
		for _, raw := range []bool{true, false} {
			t.Run(c.name+map[bool]string{false: " records", true: " raw"}[raw], func(t *testing.T) {
				l597Keys(t, on, false)
				setLite(t, true)
				resetLiteBudget()
				setRescue(t, true)
				setRst(t, true, true)
				rstBigRing(t)
				l597Hold = 2 * time.Second
				oe := smux.SessEndErr.Swap(c.sess)
				defer smux.SessEndErr.Store(oe)
				var mu sync.Mutex
				whole, failed, cut := 0, 0, 0
				var wg sync.WaitGroup
				for seed := range uint64(seeds) {
					wg.Add(1)
					go func() {
						defer wg.Done()
						w, f, x := l597WholeRun(t, raw, seed, c.sess)
						mu.Lock()
						whole, failed, cut = whole+w, failed+f, cut+x
						mu.Unlock()
					}()
				}
				wg.Wait()
				t.Logf("کامل %d، با خطا %d، ناقص با پایان تمیز %d", whole, failed, cut)
			})
		}
	}
}

func l597WholeRun(t *testing.T, raw bool, seed uint64, strict bool) (whole, failed, cut int) {
	r := rand.New(rand.NewPCG(seed, 597))
	n := &l597Net{raw: raw}
	id := 59700 + seed
	if raw {
		n.exit = newMConnExitRaw(id)
	} else {
		n.exit = newMConnExit(id)
	}
	iran, err := newMConnIran(id, n.open)
	if err != nil {
		t.Error(err)
		return
	}
	exit := n.exit
	if raw {
		iran.rescueEnable()
		exit.rescueEnable()
		iran.rawHC.Store(seed%3 != 0) // طرف نیمه‌بستن را می‌شناسد
		exit.rawHC.Store(seed%3 != 0)
		iran.raw1.rw.(smuxSub).SetHalfOpen(seed%3 != 0)
	}
	for end := time.Now().Add(5 * time.Second); liveSubs(exit) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Errorf("بذر %d: زیراتصال نخست به خارج نرسید", seed)
			return
		}
	}
	up, down := randBytes(1+r.IntN(60000), seed), randBytes(1+r.IntN(60000), seed+1000)
	if seed%4 == 1 { // یک سو تقریباً خاموش
		up = up[:1+(len(up)-1)%300]
	}
	send := func(m *mConn, b []byte, step int) {
		for len(b) > 0 {
			k := min(step, len(b))
			if _, err := m.Write(b[:k]); err != nil {
				return
			}
			b = b[k:]
			time.Sleep(time.Millisecond)
		}
		if m.CloseWrite() != nil { // مانند رله: نیمه‌بستن نشد، بستن کامل
			m.Close()
		}
	}
	type res struct {
		b   []byte
		err error
	}
	read := func(m *mConn) chan res {
		c := make(chan res, 1)
		go func() { b, err := io.ReadAll(m); c <- res{b, err} }()
		return c
	}
	cu, cd := read(exit), read(iran)
	go send(iran, up, 300+r.IntN(4000))
	go send(exit, down, 300+r.IntN(4000))
	at, side, last := time.Duration(r.IntN(25000))*time.Microsecond, r.IntN(3), r.IntN(4) == 0
	go func() {
		time.Sleep(at)
		n.kill(side, last)
	}()
	for _, x := range []struct {
		name string
		c    chan res
		want []byte
	}{{"مقصد", cu, up}, {"کاربر", cd, down}} {
		select {
		case g := <-x.c:
			switch {
			case g.err != nil:
				failed++
				if !bytes.HasPrefix(x.want, g.b) {
					t.Errorf("بذر %d: %s بایت نادرست گرفت", seed, x.name)
				}
			case !bytes.Equal(g.b, x.want):
				cut++
				if !strict { // رفتار پیشین smux: تنها شمرده می‌شود
					continue
				}
				t.Errorf("بذر %d (سو %d، پس از %v، بی‌لینک %v): %s %d از %d بایت با پایان تمیز گرفت", seed, side, at, last, x.name, len(g.b), len(x.want))
			default:
				whole++
			}
		case <-time.After(8 * time.Second):
			t.Errorf("بذر %d (سو %d، پس از %v، بی‌لینک %v): %s نه پایان گرفت نه خطا\n ایران %s\n خارج %s", seed, side, at, last, x.name, l597State1(iran), l597State1(exit))
		}
	}
	iran.Close()
	exit.Close()
	n.kill(2, true)
	return
}

func l597State1(m *mConn) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return fmt.Sprintf("ended %v closing %v rawW %v rawR %v rscCut %v phase %d wclosed %v peerFin %v subs %d sendOff %d rawSent %d rawRecvd %d rstPhase %d hold %v l597Raw %v opening %v hs %v",
		m.ended, m.closing, m.rawW.Load(), m.rawR.Load(), m.rscCut.Load(), m.rscPhase, m.wclosed, m.peerFin, len(m.subs), m.sendOff, m.rawSent.Load(), m.rawRecvd.Load(), m.rstPhase, m.rstHold, m.l597Raw != nil, m.lightOpening, m.handshaking)
}

// کاربر وسط بارگذاری RST می‌دهد (رله: abort) درست هنگام RESCUE یا ارتقا: لینک زنده
// است و FIN جریان raw به خارج می‌رسد؛ مقصد نباید آن را پایان درخواست ببیند.
// خواننده همان می‌کند که رله: EOF با نشانهٔ «رها شده» (hc213) بریدگی است.
func TestL597AbortDuringSwitch(t *testing.T) {
	setLite(t, true)
	resetLiteBudget()
	setRescue(t, true)
	setRst(t, true, true)
	l597Keys(t, true, false)
	oe := smux.SessEndErr.Swap(true)
	defer smux.SessEndErr.Store(oe)
	var wg sync.WaitGroup
	for seed := range uint64(150) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := rand.New(rand.NewPCG(seed, 5971))
			n := &l597Net{raw: true, exit: newMConnExitRaw(59900 + seed)}
			iran, err := newMConnIran(59900+seed, n.open)
			if err != nil {
				t.Error(err)
				return
			}
			exit := n.exit
			iran.rescueEnable()
			exit.rescueEnable()
			iran.SetHalfOpen(true)
			for end := time.Now().Add(5 * time.Second); liveSubs(exit) == 0 && time.Now().Before(end); {
				time.Sleep(time.Millisecond)
			}
			exit.SetHalfOpen(true)
			up := randBytes(200000, seed)
			go func() {
				for b := up; len(b) > 0; b = b[min(2000, len(b)):] {
					if _, err := iran.Write(b[:min(2000, len(b))]); err != nil {
						return
					}
					time.Sleep(200 * time.Microsecond)
				}
			}()
			go io.Copy(io.Discard, iran)
			at, gap := time.Duration(2000+r.IntN(5000))*time.Microsecond, time.Duration(r.IntN(1500))*time.Microsecond
			go func() {
				time.Sleep(at)
				if seed%2 == 0 {
					go forceUpgrade(iran)
				} else {
					iran.mu.Lock()
					ok := iran.rescueEligibleLocked(time.Now())
					iran.lightOpening = iran.lightOpening || ok
					iran.mu.Unlock()
					if ok {
						go iran.rescueStart()
					}
				}
				time.Sleep(gap)
				iran.abort()
			}()
			got, err := io.ReadAll(exit)
			if err == nil && !halfGoneNow(exit) && len(got) < len(up) {
				t.Errorf("بذر %d: مقصد %d از %d بایت با پایان تمیز | %s", seed, len(got), len(up), l597State1(exit))
			}
			exit.Close()
			n.kill(2, true)
		}()
	}
	wg.Wait()
}
