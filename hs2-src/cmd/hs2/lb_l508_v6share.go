package main

import "os"

// l508 V6SHARE (HS2_L508_V6SHARE, rc15p7 default on, =0 off; no wire change; the dialing
// side only — the edge steers new users by the dialing side's reported shares).
//
// A path's weight was local% × remote%. A path pairs two IPs of one family
// only, so a family's weight mass is cut by the other side's family split:
// with kharej {v4 34, v4 33, auto6 33} and iran {7 × v4 ~13, v6 12} the v6
// path got 33 × 12 = 396 of ~6300 (6.3%) while each IPv4 Iran IP, pairing
// with two kharej IPv4s, got 67 × 13 (14%) — the v6 Iran IP half a v4 one,
// whatever its quality, and auto2 factors (≤ 1, the best path 1) cannot raise
// it above that base.
//
// With the key on, the share is per Iran address: each Iran IP keeps its own
// configured share, split among the kharej IPs it can pair with (same family)
// by their weights. The v6 Iran IP (12) then weighs as much as an IPv4 one
// (13); auto2's factors and caps (lb2CapX × this share, cut floor) act on it
// as on any path, so a lossy v6 still drops and a good one keeps its share.
func l508V6Share() bool { return os.Getenv("HS2_L508_V6SHARE") != "0" } // rc15p7: default on (=0 off)

// l508Scale keeps the per-Iran-IP weights integer with enough precision.
const l508Scale = 1000

// lbPairWeights returns the weight of every (local i, remote j) pair that
// can be a path (nil entries are not paths: other family, or remote "").
// iranLocal: this side's list (local) is the Iran list.
func lbPairWeights(lips []string, lw []int, rips []string, rw []int, iranLocal bool) [][]int {
	ok := func(i, j int) bool { return rips[j] != "" && lbSameFamily(lips[i], rips[j]) }
	out := make([][]int, len(lips))
	for i := range lips {
		out[i] = make([]int, len(rips))
		for j := range rips {
			out[i][j] = -1
			if ok(i, j) {
				out[i][j] = lw[i] * rw[j]
			}
		}
	}
	if !l508V6Share() {
		return out
	}
	if iranLocal { // Iran dials: per local IP, split over its remote partners
		for i := range lips {
			sum := 0
			for j := range rips {
				if ok(i, j) {
					sum += rw[j]
				}
			}
			for j := range rips {
				if ok(i, j) {
					out[i][j] = 0
					if sum > 0 {
						out[i][j] = (lw[i]*rw[j]*l508Scale + sum/2) / sum
					}
				}
			}
		}
		return out
	}
	for j := range rips { // kharej dials (reverse): per remote (Iran) IP
		sum := 0
		for i := range lips {
			if ok(i, j) {
				sum += lw[i]
			}
		}
		for i := range lips {
			if ok(i, j) {
				out[i][j] = 0
				if sum > 0 {
					out[i][j] = (rw[j]*lw[i]*l508Scale + sum/2) / sum
				}
			}
		}
	}
	return out
}
