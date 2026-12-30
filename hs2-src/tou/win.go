package tou

import "time"

// Win is a sliding count of what was sent and lost one way. The zero value is
// ready; not safe for concurrent use.
type Win struct{ s []lossSample }

// winKeep is how far back samples are kept, in windows.
const winKeep = 5

// Add notes n sent, bad of them lost. d is the window later asked for: older
// samples than winKeep windows go, close ones are merged, so a Win stays small.
func (w *Win) Add(now time.Time, d time.Duration, n, bad float64) {
	if n <= 0 {
		return
	}
	bad = min(max(bad, 0), n)
	i := 0
	for i < len(w.s) && now.Sub(w.s[i].at) > winKeep*d {
		i++
	}
	if i > 0 {
		w.s = w.s[:copy(w.s, w.s[i:])]
	}
	if k := len(w.s) - 1; k >= 1 && w.s[k].at.Sub(w.s[k-1].at) < d/30 {
		w.s[k].at, w.s[k].segs, w.s[k].bad = now, w.s[k].segs+n, w.s[k].bad+bad
		return
	}
	w.s = append(w.s, lossSample{now, n, bad})
}

// Loss is the share lost in percent and the count it rests on: over the last
// d, or as far back (winKeep windows at most) as it takes to count need.
func (w *Win) Loss(now time.Time, d time.Duration, need float64) (pct, n float64) {
	var b float64
	for i := len(w.s) - 1; i >= 0; i-- {
		x := w.s[i]
		if a := now.Sub(x.at); a > winKeep*d || a > d && n >= need {
			break
		}
		n, b = n+x.segs, b+x.bad
	}
	if n == 0 {
		return -1, 0
	}
	return 100 * b / n, n
}

// Weights is the share of each side's bytes (0: Kharej to Iran, 1: Iran to
// Kharej), neither under a tenth: requests and acks need the small side too.
func Weights(down, up float64) [2]float64 {
	if down+up <= 0 {
		return [2]float64{0.5, 0.5}
	}
	d := min(max(down/(down+up), 0.1), 0.9)
	return [2]float64{d, 1 - d}
}
