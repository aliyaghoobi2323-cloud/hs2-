package tou

import (
	"errors"
	"io"
	"os"
	"strings"
	"syscall"
	"time"
)

// A carrier that works and an hs2 that does not answer inside it are two things.
//
// Production, 2027-01-01: hs2 of Iran restarted. Its GRE carrier, a process of
// its own, stayed up without a loss, but dials inside it were refused by the
// host for some seconds. One of them closed GRE for a minute (dialBad) and 30 s
// more (udpResettle); a path set to auto then waited HoldS on top: new links
// went over a TCP that loses 35 % for 95 s and 300 s.
//
//   - HS2_L83_REFUSED: a dial that was answered (refused, reset, ended) crossed
//     the carrier both ways, so it says nothing against it. Only when plain TCP
//     reaches hs2 meanwhile, refusedN times in a row over refusedFor, is hs2
//     not listening in there.
//   - HS2_L83_DIALBACK: a carrier left for failed dials alone is taken again,
//     with no hold, as soon as a probe went through it to hs2 and back
//     (cmd/hs2: ProbePath on the inner address). Without that proof the waits
//     are those of before. Each such turn makes the next proof come four times later (256 s at most).
var (
	healRefused  = os.Getenv("HS2_L83_REFUSED") != "0"
	healDialBack = os.Getenv("HS2_L83_DIALBACK") != "0"
)

const (
	refusedN   = 2
	refusedFor = time.Second      // the listeners of a starting hs2 open within one; a wrong word costs proofFirst
	refusedNew = 30 * time.Second // a dial lost this soon after an answered one is of the same restart
	proofFirst = 2 * time.Second
	proofGap   = 5 * time.Second
	proofMax   = 30 * time.Second // between two proofs that fail
)

type heal struct {
	raw      bool // the carrier by itself, at the last Tick
	silent   bool // badTill is of a dial that failed in silence
	answered time.Time
	refAt    time.Time // the first refused dial while TCP reached hs2
	refN     int

	byDial  bool // off for failed dials alone
	burst   bool // ... from a turn for the bursts (burstLeaves)
	proved  bool
	turns   int // ... so often, forgotten after deathsFor
	turnAt  time.Time
	proofAt time.Time
	gap     time.Duration
}

// DialAnswered: this failed dial reached the other host, which answered.
func DialAnswered(err error) bool {
	return healRefused && (errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF))
}

// DialRefused notes a failed dial that DialAnswered. plain: the dial over TCP
// right after it reached hs2.
func (s *Switch) DialRefused(now time.Time, plain bool) {
	h := &s.heal
	s.Spared++
	h.answered = now
	if !plain {
		h.refAt, h.refN = time.Time{}, 0
		return
	}
	if h.refAt.IsZero() {
		h.refAt = now
	}
	if h.refN++; h.refN >= refusedN && now.Sub(h.refAt) >= refusedFor {
		h.refAt, h.refN, h.silent = time.Time{}, 0, false
		s.firstBad = time.Time{}
		s.badTill, s.badAt = now.Add(dialBad), now
	}
}

// offByDial: the carrier is fine, only hs2 was not reached in it. Called as it
// goes out of use.
func (s *Switch) offByDial(now time.Time) bool {
	h := &s.heal
	if !healDialBack || !h.raw || h.silent || !now.Before(s.badTill) {
		return false
	}
	if now.Sub(h.turnAt) > deathsFor {
		h.turns = 0
	}
	h.turns, h.turnAt = h.turns+1, now
	h.byDial, h.proved, h.burst = true, false, strings.HasPrefix(s.Why, burstWhy)
	h.gap, h.proofAt = proofGap, now.Add(proofFirst<<min(2*(h.turns-1), 7))
	return true
}

// ProofDue: a probe through the carrier is wanted now.
func (s *Switch) ProofDue(now time.Time) bool {
	h := &s.heal
	return h.byDial && !h.proved && !s.On && h.raw && !now.Before(h.proofAt)
}

// Proof is its outcome.
func (s *Switch) Proof(now time.Time, ok bool) {
	h := &s.heal
	if !h.byDial || s.On {
		return
	}
	if !ok {
		h.proofAt, h.gap = now.Add(h.gap), min(2*h.gap, proofMax)
		return
	}
	h.proved, s.badTill, s.firstBad = true, time.Time{}, time.Time{}
}

// dialBack: take it again now.
func (s *Switch) dialBack(usable bool) bool { return s.heal.byDial && s.heal.proved && !s.On && usable }

// backWhy is the reason of that turn. A path that was taken for its bursts
// still is: burstLeaves knows it by this word.
func (s *Switch) backWhy(word string) string {
	why := "hs2 answers inside " + word + " again"
	if s.heal.burst {
		why = burstWhy + ", " + why
	}
	return why
}
