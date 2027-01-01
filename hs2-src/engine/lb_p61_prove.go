package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/xtaci/smux"
)

// HS2_P61_PROVE (هر دو سو؛ روشن، =0 خاموش). نوع جریان تازه kindProve؛ همتای کهنه آن را می‌بندد و کلید بی‌اثر می‌شود.
//
// قطعی ۱ ژانویهٔ ۲۰۲۷ (تانل ۱، ۰۰:۵۴:۳۰ تا ۰۰:۵۶:۳۱ تهران): فیلتر از هر جریان چند بستهٔ نخست را می‌گذراند و باقی را
// می‌انداخت. دست‌دادن و نخستین پینگ‌ها سالم بود، پس لینک تازه برپا می‌شد، چند بایتش ack می‌گرفت و داور «acks again» می‌گفت،
// مسیر پس از ۳۰ث بی‌نمونه «probing» می‌شد و کاربر دوباره به آن می‌رفت. آستانهٔ برگشت هم چون بهترین مسیر خودش ۱۰۰٪ افت داشت
// ۱۵۰٪ شد. برعکس، پس از باز شدن راه (۲۱:۲۶:۳۱) مسیری که شماره‌گیری‌اش در مرحلهٔ TLS مانده بود تا پایان خنک‌سازی ۲ دقیقه‌ای
// بیرون ماند (203.0.113.62: ۹۱ و ۱۲۲ث) و بریدهٔ سالم تا پایان ۶۰ث مهلتش.
//
// اکنون مسیری که خاموش شده، بی لینک مانده یا از خنک‌سازی برگشته «نامعلوم» است و تا مسیر دیگری هست اتصال تازه نمی‌گیرد. ایران
// روی تازه‌ترین لینک آن هر دو ثانیه p61Bytes می‌فرستد و خارج همان را برمی‌گرداند (بی کاربر). با نخستین گذر کامل، مسیر در همان
// دم در هر دو سو برمی‌گردد، بی مهلت. نمونهٔ بی‌داده دیگر سند سلامت نیست. بریدن به سبب افت (نه خاموشی) دست نخورده است.
var lbP61 = envBoolDefault("HS2_P61_PROVE", true)

const kindProve byte = 12

const (
	p61Clean byte = 1
	p61Lossy byte = 2
	p61Again byte = 3 // افت در همین یک آزمون؛ شاید مانده از پیش از باز شدن: یک بار دیگر
)

const (
	p61Bytes    = 64 << 10
	p61Chunk    = 4 << 10
	p61Idle     = 3 * time.Second  // بی هیچ پیشرفت: این جریان سیاه است
	p61Total    = 10 * time.Second // کندتر از این سند نیست
	p61Flight   = 3                // آزمون هم‌زمان روی یک مسیر
	p61Cool     = 5 * time.Second  // خنک‌سازی مسیری که دست‌دادنش بی‌پاسخ ماند
	p61OKBarMax = 0.25
	p61Forget   = time.Minute // خارج: این همه بی هیچ آزمونی، همتا دیگر آزمون نمی‌کند
	p61OldFor   = 10 * time.Minute
	p61Beat     = 15 * time.Second
)

// errP61Lossy: گذشت، ولی خارج روی همان لینک افت بالای lb2CutLoss شمرد: سیاه نیست و سهم هم نمی‌گیرد.
var errP61Lossy = errors.New("prove: passed with loss")

var errP61Again = errors.New("prove: passed with loss, once more")

var errP61Old = errors.New("prove: the peer closed the stream unanswered")

// p61Serve سمت خارج: بازتاب، سپس یک بایت پایانی که می‌گوید ایران همه را گرفت؛ پاسخ آن p61Clean یا p61Lossy است.
func p61Serve(st io.ReadWriteCloser, seen func(), proven func() byte) {
	defer st.Close()
	dl, _ := st.(interface{ SetDeadline(time.Time) error })
	start := time.Now()
	step := func() {
		if dl != nil {
			dl.SetDeadline(p61Min(time.Now().Add(p61Idle), start.Add(p61Total)))
		}
	}
	step()
	var h [4]byte
	if _, err := io.ReadFull(st, h[:]); err != nil {
		return
	}
	left := int(binary.BigEndian.Uint32(h[:]))
	if left <= 0 || left > 4*p61Bytes {
		return
	}
	seen()
	buf := make([]byte, p61Chunk)
	for left > 0 {
		step()
		n, err := st.Read(buf[:min(left, len(buf))])
		if n > 0 {
			if _, werr := st.Write(buf[:n]); werr != nil {
				return
			}
			left -= n
		}
		if err != nil {
			return
		}
	}
	step()
	if _, err := io.ReadFull(st, h[:1]); err == nil {
		st.Write([]byte{proven()})
	}
}

func p61Min(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// p61Echo سمت ایران: nil یعنی p61Bytes در هر دو سو گذشت.
func p61Echo(st *smux.Stream) error {
	defer st.Close()
	st.SetAutoWindowBackground()
	end := time.Now().Add(p61Total)
	st.SetDeadline(p61Min(time.Now().Add(p61Idle), end))
	msg := make([]byte, 5+p61Bytes)
	msg[0] = kindProve
	binary.BigEndian.PutUint32(msg[1:], p61Bytes)
	sent := make(chan struct{})
	go func() { st.Write(msg); close(sent) }()
	buf := make([]byte, p61Chunk)
	for got := 0; got < p61Bytes; {
		n, err := st.Read(buf[:min(len(buf), p61Bytes-got)])
		got += n
		if err != nil {
			if got == 0 && err == io.EOF {
				return errP61Old
			}
			return err
		}
		st.SetReadDeadline(p61Min(time.Now().Add(p61Idle), end))
	}
	<-sent // all of it came back; one writer at a time (ends by the deadline at the latest)
	if _, err := st.Write([]byte{1}); err != nil {
		return err
	}
	if _, err := io.ReadFull(st, buf[:1]); err != nil {
		return err
	}
	switch buf[0] {
	case p61Lossy:
		return errP61Lossy
	case p61Again:
		return errP61Again
	}
	return nil
}

// --- ایران ---------------------------------------------------------------

type p61Path struct {
	sus      bool // نامعلوم: تا مسیر دیگری هست اتصال تازه نمی‌گیرد
	why      string
	since    time.Time
	known    bool // دست کم یک بار گذر کرده یا آزموده شده
	alive    bool
	doubt    bool // آزمون بی کنار گذاشتن
	fails    int  // شکست پیاپی
	flight   int
	provenAt time.Time
	clean    bool         // واپسین سند بی افت بود
	testing  map[int]bool // لینک‌هایی که آزمونشان در راه است
	failID   int          // تازه‌ترین لینکی که نگذراند
}

type p61Edge struct {
	p        map[string]*p61Path
	old      int
	ok       bool // همتا دست کم یک بار پاسخ داد
	oldUntil time.Time
	beatAt   time.Time
	proven   uint64
	failed   uint64
}

func p61SilentWhy(s string) bool {
	return strings.Contains(s, "silent:") || strings.Contains(s, "unproven")
}

// p61TickLocked هر گام داور، پس از خواندن گزارش خارج و پیش از نشان لینک‌ها. Caller holds m.mu.
func (m *LinkManager) p61TickLocked(now time.Time, byPath map[string][]*managedLink) {
	st := m.steer
	if !lbP61 || st == nil {
		return
	}
	e := st.p61
	if e == nil {
		e = &p61Edge{p: map[string]*p61Path{}}
		st.p61 = e
	}
	if now.Before(e.oldUntil) {
		return
	}
	for k := range byPath {
		if e.p[k] == nil {
			e.p[k] = &p61Path{doubt: true}
		}
	}
	for k, p := range e.p {
		ls := byPath[k]
		if len(ls) == 0 {
			if p.alive {
				p.alive = false
				m.p61SuspectLocked(k, p, now, "no link left")
			}
			continue
		}
		p.alive = true
		if own := ownLinksOf(ls); len(own) > 0 {
			ls = own // lb_l83_turn.go
		}
		if p.sus {
			continue
		}
		fresh := p.provenAt.IsZero() || now.Sub(p.provenAt) > lb2QualEvery+controlInterval // حکم کهنهٔ پیش از سند
		if q := st.judge.p[k]; fresh && q != nil && q.cut && p61SilentWhy(q.cutWhy) {
			m.p61SuspectLocked(k, p, now, q.cutWhy)
			continue
		}
		if fresh && st.active && st.repCut[k] {
			for _, rp := range st.rep.Paths {
				if rp.Cut && rp.Remote+">"+rp.Local == k && p61SilentWhy(rp.Reason) {
					m.p61SuspectLocked(k, p, now, rp.Reason)
					break
				}
			}
			if p.sus {
				continue
			}
		}
		// لینک تازه چند پینگ نخست را پاسخ می‌دهد و نمی‌گذارد مسیر خاموش شمرده شود: آن را سند سلامت نگیر، بیازما.
		sil, ans := 0, 0
		for _, ml := range ls {
			switch l500LinkState(ml.mtr, l500PingSilAfter) {
			case 1:
				sil++
			case 2:
				if now.Sub(ml.born) >= 15*time.Second {
					ans++
				}
			}
		}
		if sil >= 2 && sil > ans && fresh {
			p.doubt = true
		} else if p.known && p.flight == 0 && p.doubt && p.fails == 0 && now.Sub(e.beatAt) > p61Beat/2 {
			p.doubt = false
		}
	}
	beat := false
	if now.Sub(e.beatAt) >= p61Beat {
		for _, p := range e.p {
			beat = beat || p.sus
		}
	}
	for _, p := range e.p {
		if beat && !p.sus && p.alive { // یکی از سالم‌ها: خارج بداند که آزمون زنده است
			p.doubt, e.beatAt = true, now
			break
		}
	}
	for k, p := range e.p {
		if (p.sus || p.doubt) && p.alive && p.flight < p61Flight {
			m.p61TestLocked(k, p, ownLinksOf(byPath[k]))
		}
	}
	m.p61ApplyLocked(byPath)
}

func (m *LinkManager) p61SuspectLocked(k string, p *p61Path, now time.Time, why string) {
	p.sus, p.why, p.since, p.fails = true, why, now, 0
	if len(why) > 90 {
		why = why[:90]
	}
	m.steer.logs = append(m.steer.logs, fmt.Sprintf("lb p61: path %s unproven (%s) — no new connection until %d KB pass both ways on a test link", k, why, p61Bytes>>10))
}

// p61TestLocked: تنها تازه‌ترین لینک. لینک کهنه سند نیست: فیلتر جریان‌های تازه را می‌بندد و جریان کهنه شاید هنوز بگذرد.
func (m *LinkManager) p61TestLocked(k string, p *p61Path, ls []*managedLink) {
	var best *managedLink
	fell := m.steer.carrier[k] == tcpFell // lb_dirfall.go: such a Kharej knows the test, no need to wait up to 5 s for its first ping answer
	for _, ml := range ls {
		if _, ok := ml.link.(rawStreamOpener); !ok || !ml.link.Alive() || ml.mtr == nil || !ml.mtr.peerSeen.Load() && !fell {
			continue
		}
		if best == nil || ml.id > best.id {
			best = ml
		}
	}
	if best == nil || best.id < p.failID || p.testing[best.id] {
		return
	}
	if p.testing == nil {
		p.testing = map[int]bool{}
	}
	id := best.id
	p.testing[id] = true
	p.flight++
	ro := best.link.(rawStreamOpener)
	go func() {
		s, err := ro.OpenRawStream()
		if err == nil {
			err = p61Echo(s)
		}
		m.p61Done(k, p, id, err)
	}()
}

func (m *LinkManager) p61Done(k string, p *p61Path, id int, err error) {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.steer
	e := st.p61
	p.flight--
	delete(p.testing, id)
	clean := err == nil
	if errors.Is(err, errP61Lossy) {
		err = nil
	}
	switch {
	case errors.Is(err, errP61Again): // گام بعد دوباره
		p.known = true
	case err == nil && id < p.failID: // لینکی تازه‌تر از این در همین میان سیاه بود
	case err == nil:
		e.ok, e.old = true, 0
		e.proven++
		was := p.sus
		p.sus, p.doubt, p.known, p.fails, p.provenAt, p.clean = false, false, true, 0, now, clean
		if !was {
			return
		}
		if !clean { // حکم افت را گزارش بعدی خارج می‌آورد
			st.logs = append(st.logs, fmt.Sprintf("lb p61: path %s passes data again after %s, with loss — its share waits for the loss rule", k, fmtDur(now.Sub(p.since))))
			return
		}
		st.logs = append(st.logs, fmt.Sprintf("lb p61: path %s proven after %s (%s): %d KB passed both ways on link %d — back in service (proven %d failed %d)", k, fmtDur(now.Sub(p.since)), p61Short(p.why), p61Bytes>>10, id, e.proven, e.failed))
		if q := st.judge.p[k]; q != nil {
			p61Clear(q, now)
			q.factor = 1
		}
		byPath := map[string][]*managedLink{}
		for _, ml := range m.links {
			if mp := mlPath(ml); mp != "" && ml.link.Alive() {
				byPath[mp] = append(byPath[mp], ml)
			}
		}
		for _, ml := range byPath[k] {
			ml.steer.off = false
		}
		m.p61ApplyLocked(byPath)
		m.fallProvenLocked(k) // lb_fallfill.go
		m.p61MarkLocked(byPath)
		m.steerGen.Add(1)
		m.b327FacTickLocked()
	case errors.Is(err, errP61Old) && !e.ok:
		if e.old++; e.old >= 3 {
			e.old, e.oldUntil = 0, now.Add(p61OldFor)
			for _, x := range e.p {
				x.sus, x.doubt = false, false
			}
			st.logs = append(st.logs, "lb p61: the other server does not answer path tests (older hs2) — paths are judged as before")
		}
	default:
		e.failed++
		p.known = true
		p.fails++
		p.failID = max(p.failID, id)
		if p.doubt && !p.sus && p.fails >= 2 && p.alive {
			m.p61SuspectLocked(k, p, now, "links answer their first packets only")
		}
	}
}

func p61Short(s string) string {
	if i := strings.IndexByte(s, ':'); i > 0 && i < 40 {
		return s[:i]
	}
	if len(s) > 40 {
		return s[:40]
	}
	return s
}

// p61Clear: سند گذر داده همهٔ حکم‌های خاموشی را می‌بندد؛ نمونه‌گیری از نو.
func p61Clear(q *q2Path, now time.Time) {
	if q.cut && !p61SilentWhy(q.cutWhy) {
		return // بریده به سبب افت: کار داور
	}
	if q.cut {
		q.uncutAt = now
	}
	q.cut, q.cutWhy, q.bad, q.overRuns, q.okSince = false, "", 0, 0, time.Time{}
	q.have, q.silentRuns, q.silentHeld, q.ramp, q.target = false, 0, false, 0, 1
}

// p61GoodLocked: مسیری هست که نامعلوم نیست و لینک کاری دارد.
func (m *LinkManager) p61GoodLocked(byPath map[string][]*managedLink) bool {
	for k, ls := range byPath {
		if p := m.steer.p61.p[k]; p == nil || p.sus {
			continue
		}
		for _, ml := range ls {
			if ml.serving() && l500LinkState(ml.mtr, l500PingSilAfter) != 1 {
				return true
			}
		}
	}
	return false
}

// p61ApplyLocked: سهم نامعلوم‌ها صفر (اگر مسیر دیگری هست)؛ مسیر تازه‌اثبات‌شده پیش از گزارش بعدی خارج سهم خود را دارد.
func (m *LinkManager) p61ApplyLocked(byPath map[string][]*managedLink) {
	st := m.steer
	st.p61Out = nil
	if !st.active {
		return
	}
	good := m.p61GoodLocked(byPath)
	for k, p := range st.p61.p {
		if _, ok := st.repShare[k]; !ok {
			continue
		}
		switch {
		case p.sus && good:
			if st.p61Out == nil {
				st.p61Out = map[string]bool{}
			}
			st.p61Out[k] = true
			st.repCut[k], st.repOK[k], st.repFactor[k] = true, false, lb2Floor
		case !p.sus && p.clean && st.repCut[k] && !p.provenAt.IsZero() && st.rep != nil && st.rep.At.Before(p.provenAt.Add(500*time.Millisecond)):
			for _, rp := range st.rep.Paths {
				if rp.Remote+">"+rp.Local == k && p61SilentWhy(rp.Reason) {
					st.repCut[k], st.repFactor[k], st.repShare[k] = false, 1, max(st.repShare[k], st.repSet[k])
				}
			}
		}
	}
}

// p61MarkLocked: هیچ لینک مسیر نامعلوم اتصال تازه نمی‌گیرد (بی lb2Keep).
func (m *LinkManager) p61MarkLocked(byPath map[string][]*managedLink) {
	for k := range m.steer.p61Out {
		for _, ml := range byPath[k] {
			ml.steer.off = true
		}
	}
}

// --- خارج ----------------------------------------------------------------

type p61Exit struct {
	mu    sync.Mutex           // برگ
	peer  bool                 // ایران آزمون می‌کند
	quiet time.Duration        // با مسیر سالم و بی هیچ آزمون
	unp   map[string]time.Time // نامعلوم از
	loss  map[string]bool      // یک آزمون با افت گذشت
}

func (x *p61Exit) seen() {
	x.mu.Lock()
	x.peer, x.quiet = true, 0
	x.mu.Unlock()
}

func (x *p61Exit) on() bool {
	if !lbP61 {
		return false
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.peer
}

// mark نشان می‌زند؛ true: تازه.
func (x *p61Exit) mark(k string, now time.Time) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	if !lbP61 || !x.peer || !x.unp[k].IsZero() {
		return false
	}
	if x.unp == nil {
		x.unp = map[string]time.Time{}
	}
	x.unp[k] = now
	return true
}

func (x *p61Exit) held(k string) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return !x.unp[k].IsZero()
}

// again: نخستین گذر با افت یک مسیر نامعلوم.
func (x *p61Exit) again(k string) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.unp[k].IsZero() || x.loss[k] {
		return false
	}
	if x.loss == nil {
		x.loss = map[string]bool{}
	}
	x.loss[k] = true
	return true
}

func (x *p61Exit) clear(k string) (time.Time, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	delete(x.loss, k)
	t, ok := x.unp[k]
	delete(x.unp, k)
	return t, ok
}

// age: ایران دیگر آزمون نمی‌کند (نسخهٔ کهنه بازگشته): نشان‌ها می‌افتند. تنها زمانی شمرده می‌شود که مسیری سالم هست (ایران با
// نامعلومی یک مسیر، سالم‌ها را هم هر p61Beat می‌آزماید)؛ در قطعی کامل نرسیدن آزمون معنایی ندارد.
func (x *p61Exit) age(ok bool) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	if len(x.unp) == 0 || !ok {
		return false
	}
	if x.quiet += lb2QualEvery; x.quiet < p61Forget {
		return false
	}
	x.peer, x.unp, x.quiet = false, nil, 0
	return true
}

// p61Stream یک آزمون روی لینک mtr.
func (b *LB) p61Stream(st io.ReadWriteCloser, mtr *linkMeter) {
	if b == nil || !lbP61 {
		st.Close()
		return
	}
	var at tcpStat // شمارنده‌ها هنگام رسیدن آزمون: بازفرست‌های پیش از آن از خود سیاهی است
	p61Serve(st, func() { b.p61.seen(); at, _ = b.p61Stats(mtr) }, func() byte { return b.p61Proven(mtr, at) })
}

// p61Stats شمارنده‌های TCP لینک mtr و مسیرش (-1: دیگر نیست). بی قفل b.mu خوانده می‌شود.
func (b *LB) p61Stats(mtr *linkMeter) (ts tcpStat, j int) {
	b.mu.Lock()
	j = -1
	var stats func() (tcpStat, bool)
	for l, h := range b.hooks {
		if h.mtr == mtr && mtr != nil {
			j, stats = b.held[l], h.stats
			break
		}
	}
	b.mu.Unlock()
	if stats != nil {
		ts, _ = stats()
	}
	return
}

func (b *LB) p61Proven(mtr *linkMeter, at tcpStat) byte {
	ts, j := b.p61Stats(mtr)
	loss := 0.0
	if ts.segsOut > at.segsOut && ts.retrans > at.retrans {
		loss = float64(ts.retrans-at.retrans) / float64(ts.segsOut-at.segsOut)
	}
	verdict := p61Clean
	if loss > lb2CutLoss {
		verdict = p61Lossy
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if j < 0 || j >= len(b.paths) {
		return verdict
	}
	k, now := b.paths[j].Name(), b.now()
	if warmLossOn && b.carrier[k] && !mtr.udp { // لینک TCP کنار حامل: از حامل مسیر چیزی نمی‌گوید؛ روی لینکی دیگر
		return p61Again
	}
	if verdict == p61Lossy && b.p61.again(k) {
		return p61Again
	}
	t, ok := b.p61.clear(k)
	if !ok {
		return verdict
	}
	if verdict == p61Lossy {
		if b.judge != nil { // سیاه نیست ولی پرافت است: بریدهٔ عادی، با مهلت عادی
			q := b.judge.path(k)
			q.cut, q.cutAt, q.okSince, q.have, q.lastRead = true, now, time.Time{}, true, now
			q.ewma, q.raw, q.silentRuns, q.silentHeld, q.hold = loss, loss, 0, false, lb2Hold
			q.cutWhy = fmt.Sprintf("loss %.1f%% on the path test", 100*loss)
		}
		b.log("lb p61: path %s passes data again after %s, with loss %.1f%% — left to the loss rule", k, fmtDur(now.Sub(t)), 100*loss)
		return verdict
	}
	if b.judge != nil {
		if q := b.judge.p[k]; q != nil {
			if q.cut && !p61SilentWhy(q.cutWhy) {
				return verdict
			}
			p61Clear(q, now)
		}
	}
	b.mult[j] = max(b.mult[j], 0.5)
	b.log("lb p61: path %s proven after %s: %d KB passed both ways — its share comes back", k, fmtDur(now.Sub(t)), p61Bytes>>10)
	go b.fillMin()
	return verdict
}

// p61Cooldown: دست‌دادن بی‌پاسخ (i/o timeout، نه رد شدن) هر p61Cool دوباره آزموده می‌شود، نه هر دو دقیقه.
func (b *LB) p61Cooldown(cd time.Duration, err error) time.Duration {
	var ne net.Error
	if cd > p61Cool && b.p61.on() && (errors.As(err, &ne) && ne.Timeout() || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errNoParked)) {
		return p61Cool
	}
	return cd
}

// p61AdaptLocked پس از داوری: بریدهٔ خاموش نامعلوم می‌شود و نامعلوم در کف می‌ماند. Caller holds b.mu.
func (b *LB) p61AdaptLocked(now time.Time, target []float64) {
	if !b.p61.on() {
		return
	}
	ok := false
	for _, p := range b.paths {
		q := b.judge.p[p.Name()]
		ok = ok || q != nil && q.have && !q.cut && q.silentRuns == 0 && q.lastRead.Equal(now) && q.raw < p61OKBarMax && !b.p61.held(p.Name())
	}
	if b.p61.age(ok) {
		b.log("lb p61: the edge runs no path test for %s — paths are judged as before", fmtDur(p61Forget))
		return
	}
	for j, p := range b.paths {
		k := p.Name()
		if q := b.judge.p[k]; q != nil && q.cut && (q.silentRuns > 0 || p61SilentWhy(q.cutWhy)) && b.p61.mark(k, now) {
			if !p61SilentWhy(q.cutWhy) {
				q.cutWhy = "silent: " + q.cutWhy // حکم یک IP هم از خاموشی بود
			}
			b.log("lb p61: path %s unproven (%s) — held at its floor until the edge's test passes", k, p61Short(q.cutWhy))
		}
		if b.p61.held(k) {
			target[j] = min(target[j], lb2Floor)
		}
	}
}

// p61Hold: داور این بریده را بی سند گذر برنمی‌گرداند.
func (j *q2Judge) p61Hold(k string, q *q2Path) bool {
	return j.p61 != nil && p61SilentWhy(q.cutWhy) && j.p61(k)
}
