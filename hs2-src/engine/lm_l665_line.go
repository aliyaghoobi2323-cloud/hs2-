package engine

import (
	"fmt"
	"log"
	"time"
)

// l665Every: سطر کوتاه شمارنده‌های l655 هر ۶۰ ثانیه، تنها با HS2_L655_TXSTUCK. سطر b458 همان‌ها را در پایان
// یک سطر بلند دارد و تنها وقتی چاپ می‌شود که شمارنده‌های b458 تکان خورده باشند.
const l665Every = int(time.Minute / l655Tick)

func l665Line(links int) string {
	s := &l655Stat
	return fmt.Sprintf("l665 txstuck: links %d marked %d now %d cleared %d replaced %d back %d capped %d limit %d per %s heard %d quiet %d heardmark %v rest %d",
		links, s.marked.Load(), s.now.Load(), s.cleared.Load(), s.replaced.Load(), s.back.Load(), s.capped.Load(), l655Limit(links), l655Win,
		s.heard.Load(), s.quiet.Load(), l662Heard.Load(), s.rest.Load())
}

// l655Limit: بیشترین جایگزینی هم‌زمان و در هر l655Win.
func l655Limit(links int) int { return max(1, links/16) }

// HS2_L665_MARKLOG (تنها آزمایشگاه، پیش‌فرض خاموش): یک سطر برای هر نشان و پاک شدن آن، با سرعت لینک پیش از ایست.
var l665MarkLog = envBoolDefault("HS2_L665_MARKLOG", false)

// l665St: سرعت تأیید لینک در واپسین پنجرهٔ ۱ تا ۲ ثانیه‌ای که پیشرفت داشت.
type l665St struct {
	at   int64
	b    uint64
	rate float64 // بایت بر ثانیه
	on   int64
}

func (r *l665St) note(ml *managedLink, s *l655St, st tcpStat, now, rd int64, was, on bool) {
	if r.at == 0 {
		r.at, r.b = now, st.bytesAcked
	} else if d := time.Duration(now - r.at); d >= time.Second && s.progAt == now {
		r.rate = float64(st.bytesAcked-r.b) / d.Seconds()
		r.at, r.b = now, st.bytesAcked
	}
	ms := func(n int64) int64 { return n / int64(time.Millisecond) }
	switch {
	case on && !was:
		r.on = now
		log.Printf("l665 mark link %d %s stall=%dms read=%dms rto=%dms backoff=%d ca=%d unacked=%d notsent=%d rtt=%dms rate=%.0fKBps", ml.id, mlPath(ml), ms(now-s.progAt), ms(now-rd),
			st.rtoUs/1000, st.backoff, st.caState, st.unacked, st.notsent, st.rttUs/1000, r.rate/1e3)
	case was && !on:
		log.Printf("l665 clear link %d after=%dms", ml.id, ms(now-r.on))
	}
}
