package engine

import (
	"testing"
	"time"
)

// l652: تکرار ۱۶ شناسه در l649. عمر سنگ‌قبر به جای آن در نسل بسته است: شناسه‌ای که درست پیش از چرخش پایان یافت
// ۳۰ ثانیه می‌ماند، نه ۶۰. زیراتصال سازندهٔ همان شناسه روی لینکی که TCP آن از قطع جان به در برد ۳۹ تا ۶۳ ثانیه
// پس از پایان رسید (دو قطع ۲۰ ثانیه‌ای با ۱۲ ثانیه فاصله). با عمر بلند هیچ‌یک از این سن‌ها نمی‌افتد.
func TestL652TombGenerations(t *testing.T) {
	old := l641Tomb.Load()
	t.Cleanup(func() { l641Tomb.Store(old) })
	for _, c := range []struct {
		name     string
		long     bool
		life     time.Duration
		end, arr time.Duration // از آغاز نسل
		want     bool
	}{
		{"کوتاه، پایان پیش از چرخش، سن ۳۹", false, l642TombMin, 25 * time.Second, 64 * time.Second, false},
		{"کوتاه، پایان پس از چرخش، سن ۳۹", false, l642TombMin, 31 * time.Second, 70 * time.Second, true},
		{"کوتاه، سن ۶۳", false, l642TombMin, 10 * time.Second, 73 * time.Second, false},
		{"بلند، پایان پیش از چرخش، سن ۳۹", true, l641TombFor, l641TombFor - time.Second, l641TombFor + 38*time.Second, true},
		{"بلند، سن ۶۳", true, l641TombFor, 10 * time.Second, 73 * time.Second, true},
		{"بلند، پایان پیش از چرخش، سن ۱۶۹", true, l641TombFor, l641TombFor - time.Second, 2*l641TombFor - 2*time.Second, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			l641Tomb.Store(c.long)
			l641TombSet(t, c.life)
			var tb l502Tombs
			t0 := time.Now()
			tb.add(1, t0, true)
			tb.add(2, t0.Add(c.end), true)
			for d := c.end; d < c.arr; d += 500 * time.Millisecond { // پایان‌های دیگر نسل‌ها را می‌چرخانند
				tb.add(uint64(1000+d/time.Millisecond), t0.Add(d), true)
			}
			if got := tb.used(2, t0.Add(c.arr)); got != c.want {
				t.Fatalf("سنگ‌قبر %v، انتظار %v", got, c.want)
			}
		})
	}
	// لینک خاموش در خارج تا ۱۶۰ ثانیه زنده می‌ماند.
	if l641TombFor < 165*time.Second {
		t.Fatalf("عمر سنگ‌قبر %v کوتاه است", l641TombFor)
	}
}
