// This file holds the unit tests of the circuit breaker and of the gate
// that puts each C API call under it. A give-back is the gate handing back
// a half-open probe whose call produced no result, which reopens the
// breaker with its window over. The tests run in the test process on a
// clock the test advances, and they dial nothing.
package qdb

import (
	"errors"
	"testing"
	"time"

	qdbapi "github.com/bureau14/qdb-api-go/v3"
	"pgregory.net/rapid"

	"github.com/bureau14/qdb-api-rest/internal/config"
)

// testClock is a clock that moves only when the test advances it.
type testClock struct{ t time.Time }

func (k *testClock) now() time.Time { return k.t }

// setBreaker puts the breaker in position pos with its window ending at
// openUntil and its failure streak at failures, as no sequence of calls
// could do in one step.
func setBreaker(b *breaker, pos breakerState, openUntil time.Time, failures int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pos, b.openUntil, b.failures = pos, openUntil, failures
}

// breakerAt reads the breaker's position, window and failure streak
// without admitting a call, which would move an open breaker past its
// window to half-open.
func breakerAt(b *breaker) (breakerState, time.Time, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pos, b.openUntil, b.failures
}

// breakerAction is one step of a drawn sequence.
type breakerAction int

const (
	actAdmit breakerAction = iota
	actSuccess
	actFailure
	actGiveBack
	actAdvance
)

// breakerStep is what runBreaker hands a check after each action: the
// action, what the test knew before the action, and what allow answered
// when the action admitted a call.
type breakerStep struct {
	action    breakerAction
	threshold int
	window    time.Duration
	// probeWaited says that a probe the test was given waited for a
	// result before the action.
	probeWaited bool
	// failures counts the failures the test recorded since the last
	// success, before the action.
	failures int
	probe    bool
	err      error
}

// runBreaker drives a breaker through a drawn sequence of actions and
// hands each step to check.
func runBreaker(t *rapid.T, check func(t *rapid.T, s breakerStep)) {
	// The test keeps what it knows of the breaker from the actions it
	// took, so each check compares the breaker with values it built and
	// not with a second copy of the breaker's logic.
	//
	//  1. It builds a breaker on a clock that only the test advances.
	//  2. It runs each action, updates what the test knows, and hands the
	//     step to the check.

	// 1. build the breaker
	// A small threshold and a window of whole seconds let a sequence of a
	// few dozen actions reach every state, including a second opening.
	threshold := rapid.IntRange(1, 4).Draw(t, "threshold")
	window := time.Duration(rapid.IntRange(1, 60).Draw(t, "window seconds")) * time.Second
	clock := &testClock{t: time.Unix(0, 0)}
	b := newBreaker(threshold, window, clock.now)
	probeWaits, failures := false, 0

	// 2. run and check each action
	actions := rapid.SliceOfN(rapid.SampledFrom([]breakerAction{
		actAdmit, actSuccess, actFailure, actGiveBack, actAdvance,
	}), 1, 60).Draw(t, "actions")
	for _, a := range actions {
		s := breakerStep{action: a, threshold: threshold, window: window, probeWaited: probeWaits, failures: failures}
		switch a {
		case actAdmit:
			s.probe, s.err = b.allow()
			probeWaits = probeWaits || s.probe
		case actSuccess:
			// Any recorded result moves a half-open breaker, whichever call
			// fed it, so the test's probe no longer holds the breaker.
			b.recordSuccess()
			probeWaits, failures = false, 0
		case actFailure:
			b.recordFailure()
			probeWaits = false
			failures++
		case actGiveBack:
			// The gate gives back only its own probe, so the test does too.
			if probeWaits {
				b.giveBackProbe()
				probeWaits = false
			}
		case actAdvance:
			// An advance may stop inside the window, at its end or past it,
			// and an advance of 0 lets the next admission land at the same
			// instant.
			step := rapid.IntRange(0, 2*int(window/time.Second)).Draw(t, "advance seconds")
			clock.t = clock.t.Add(time.Duration(step) * time.Second)
		}
		check(t, s)
	}
}

// refusal returns the breaker's refusal in err, or nil when err is not one.
func refusal(err error) *BreakerOpenError {
	var open *BreakerOpenError
	if errors.As(err, &open) {
		return open
	}
	return nil
}

func TestBreakerAdmitsOneProbeAtATime(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		runBreaker(t, func(t *rapid.T, s breakerStep) {
			if s.action == actAdmit && s.probeWaited && s.probe {
				t.Fatal("a second probe was admitted while the first waited for its result")
			}
		})
	})
}

func TestBreakerRefusesDuringProbeWithFullWindow(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		runBreaker(t, func(t *rapid.T, s breakerStep) {
			open := refusal(s.err)
			if s.action != actAdmit || open == nil {
				return
			}
			if s.probeWaited && open.RetryAfter != s.window {
				t.Fatalf("refused during a probe with a hint of %s, want the window %s", open.RetryAfter, s.window)
			}
			// An open breaker refuses with what remains of its window, and a
			// breaker with a probe in flight refuses with the whole window, so
			// no hint exceeds the window.
			if open.RetryAfter <= 0 || open.RetryAfter > s.window {
				t.Fatalf("refused with a hint of %s, want one in (0, %s]", open.RetryAfter, s.window)
			}
		})
	})
}

func TestBreakerReopensAfterGiveBack(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		gaveBack := false
		runBreaker(t, func(t *rapid.T, s breakerStep) {
			// The admission must follow the give-back directly, because an
			// advance in between would reach the probe through the end of
			// the window too, and the check would not tell the two apart.
			if s.action == actGiveBack {
				gaveBack = s.probeWaited
				return
			}
			if s.action == actAdmit && gaveBack && !s.probe {
				t.Fatalf("the admission after a give-back was not the probe: %v", s.err)
			}
			gaveBack = false
		})
	})
}

func TestBreakerOpensOnlyAtThreshold(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		runBreaker(t, func(t *rapid.T, s breakerStep) {
			// The test's count also counts a failed probe, which the breaker
			// leaves out, but only once the count has reached the threshold,
			// so below it the two counts agree.
			if s.action == actAdmit && s.failures < s.threshold && (s.err != nil || s.probe) {
				t.Fatalf("%d failures of %d refused or probed a call: %v", s.failures, s.threshold, s.err)
			}
		})
	})
}

// TestBreakerHintDuringProbeIsOpenFor pins the wait that a call refused
// during a probe hears, the full window, as a case of its own.
func TestBreakerHintDuringProbeIsOpenFor(t *testing.T) {
	clock := &testClock{t: time.Unix(0, 0)}
	b := newBreaker(1, time.Minute, clock.now)
	b.recordFailure()
	// Past the window, the first admission becomes the probe, so the
	// second is refused while the probe is in flight.
	clock.t = clock.t.Add(2 * time.Minute)
	if probe, err := b.allow(); !probe || err != nil {
		t.Fatalf("want the probe after the window, got probe %v, err %v", probe, err)
	}
	_, err := b.allow()
	if open := refusal(err); open == nil || open.RetryAfter != time.Minute {
		t.Fatalf("want a refusal with a hint of 1m during the probe, got %v", err)
	}
}

// TestGateFeedsBreaker runs one request through the gate, as Call does,
// and checks where the request leaves the breaker. The probe rows check
// that a probe's answer closes the breaker, that its failure reopens it,
// and that a probe that failed before the network gives itself back. The
// request rows check that a failed request counts toward the threshold
// whatever calls it answered first, and that an answered request resets
// the streak.
func TestGateFeedsBreaker(t *testing.T) {
	// ErrConnectionReset is an ErrorType that IsClusterUnavailable
	// matches, as a lost cluster returns it.
	lost := qdbapi.ErrConnectionReset
	rows := []struct {
		name string
		// probe starts the breaker open with its window over, so the first
		// call is the probe. Otherwise the breaker starts closed, one
		// failure below the threshold.
		probe bool
		// calls are the results of the request's calls in order, and the
		// request settles with the last one, as Call settles its error.
		calls []error
		want  breakerState
		// windowOver says that the breaker reopened with its window over,
		// as a give-back leaves it.
		windowOver bool
	}{
		{"probe answered", true, []error{nil}, breakerClosed, false},
		{"probe found the cluster unavailable", true, []error{lost}, breakerOpen, false},
		{"probe failed in Go", true, []error{errors.New("invalid time range")}, breakerOpen, true},
		{"request failed after an answered call", false, []error{nil, lost}, breakerOpen, false},
		{"request answered", false, []error{nil}, breakerClosed, false},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			clock := &testClock{t: time.Unix(0, 0)}
			c := New(config.Default(), clock.now)
			defer closeCluster(t, c)
			threshold := c.poolCfg.Breaker.Failures
			if row.probe {
				// An open breaker whose window ends now, with the streak an
				// opened breaker has, admits the next call as the probe.
				setBreaker(c.breaker, breakerOpen, clock.t, threshold)
			} else {
				setBreaker(c.breaker, breakerClosed, time.Time{}, threshold-1)
			}

			for _, want := range row.calls {
				if err := c.gate().run(func() error { return want }); !errors.Is(err, want) {
					t.Fatalf("want the call's error %v, got %v", want, err)
				}
			}
			c.gate().settle(row.calls[len(row.calls)-1])

			pos, until, failures := breakerAt(c.breaker)
			windowOver := !until.After(clock.t)
			if pos != row.want || (pos == breakerOpen && windowOver != row.windowOver) {
				t.Fatalf("after the request the breaker is %s until %s, want %s with its window over: %v", pos, until, row.want, row.windowOver)
			}
			// A closed breaker forgets its streak once a request is
			// answered.
			if pos == breakerClosed && failures != 0 {
				t.Fatalf("after an answered request the streak is %d, want 0", failures)
			}
		})
	}
}

func TestGateGivesBackAPanickingProbe(t *testing.T) {
	// The cluster dials nothing, because the gate runs a closure and not
	// the binding.
	//
	//  1. It ends the breaker's window, so the next gated call is the
	//     probe.
	//  2. It runs a gated call that panics and recovers the panic.
	//  3. It checks that the breaker reopened with its window over and
	//     that the next admission is the probe.
	clock := &testClock{t: time.Unix(0, 0)}
	c := New(config.Default(), clock.now)
	defer closeCluster(t, c)

	// 1. end the window
	setBreaker(c.breaker, breakerOpen, clock.t, c.poolCfg.Breaker.Failures)

	// 2. panic inside the gate
	func() {
		defer func() { _ = recover() }()
		_ = c.gate().run(func() error { panic("the call failed in Go code") })
	}()

	// 3. check the breaker
	if pos, until, _ := breakerAt(c.breaker); pos != breakerOpen || until.After(clock.t) {
		t.Fatalf("after a panicking probe the breaker is %s until %s, want open with its window over", pos, until)
	}
	if probe, err := c.breaker.allow(); !probe || err != nil {
		t.Fatalf("the call after a panicking probe was not the probe: probe %v, err %v", probe, err)
	}
}
