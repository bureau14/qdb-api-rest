package qdb

import (
	"errors"
	"fmt"
	"sync"
	"time"

	qdbapi "github.com/bureau14/qdb-api-go/v3"

	"github.com/bureau14/qdb-api-rest/internal/olap"
)

// breakerState is the circuit breaker's position.
type breakerState int

const (
	breakerClosed breakerState = iota
	breakerOpen
	breakerHalfOpen
)

// String answers the state's label value on the breaker_state series.
func (s breakerState) String() string {
	switch s {
	case breakerOpen:
		return "open"
	case breakerHalfOpen:
		return "half_open"
	default:
		return "closed"
	}
}

// breaker fails fast for a cluster that stops answering. breakerGate, in
// cluster.go, asks it before each C API call, counts each call that found
// the cluster unavailable, and resets the count when a whole request got
// the cluster's answer. The breaker opens for openFor, its window, after
// threshold failures with no answered request between them. After the
// window it admits one call as the probe. The probe's answer closes the
// breaker, and its failure reopens it. A probe whose call ends without the
// cluster's answer is given back, which reopens the breaker with its
// window already over. A call admitted before the breaker opened can still
// reopen it while the probe runs.
type breaker struct {
	mu        sync.Mutex
	pos       breakerState
	failures  int
	openUntil time.Time
	threshold int
	openFor   time.Duration
	now       func() time.Time
}

func newBreaker(threshold int, openFor time.Duration, now func() time.Time) *breaker {
	return &breaker{pos: breakerClosed, threshold: threshold, openFor: openFor, now: now}
}

// state returns the breaker's position without admitting a call.
func (b *breaker) state() breakerState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pos
}

// BreakerOpenError is the error of a C API call that the breaker refused.
// The HTTP layer maps it to 503 with a Retry-After of RetryAfter.
type BreakerOpenError struct {
	RetryAfter time.Duration
}

func (e *BreakerOpenError) Error() string {
	return fmt.Sprintf("qdb: circuit breaker open, retry after %s", e.RetryAfter)
}

// allow decides whether a call may proceed. A nil error admits the call,
// and probe says whether it is the half-open probe. It refuses a call with
// a *BreakerOpenError whose RetryAfter, how long the caller should wait
// before it tries again, is always positive, because configuration
// validation keeps openFor positive.
func (b *breaker) allow() (probe bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.pos {
	case breakerOpen:
		if remaining := b.openUntil.Sub(b.now()); remaining > 0 {
			// The breaker is still open, so the call fails fast and the
			// caller hears when to come back.
			return false, &BreakerOpenError{RetryAfter: remaining}
		}
		// The window has passed, so this caller becomes the probe.
		b.pos = breakerHalfOpen
		return true, nil
	case breakerHalfOpen:
		// A probe is in flight, so everyone else keeps failing fast. A
		// probe that fails reopens the breaker for a full window, so the
		// caller hears a full window.
		return false, &BreakerOpenError{RetryAfter: b.openFor}
	default:
		// The breaker is closed, so every call proceeds.
		return false, nil
	}
}

// giveBackProbe gives back a probe that fed the breaker no result. A
// half-open breaker reopens with its window already over, so the next call
// becomes the probe. The gate calls it after its probe's call, only when
// the call fed nothing. In any other state a result already moved the
// breaker, and nothing changes.
func (b *breaker) giveBackProbe() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pos == breakerHalfOpen {
		b.pos = breakerOpen
		b.openUntil = b.now()
	}
}

// recordSuccess closes the breaker and forgets the failure streak. The
// gate calls it when the half-open probe got the cluster's answer.
func (b *breaker) recordSuccess() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pos = breakerClosed
	b.failures = 0
}

// forgetFailures resets the failure streak of a closed breaker. The gate
// calls it when a whole request got the cluster's answer. An open or
// half-open breaker waits for its probe, so it stays as it is, even for a
// request admitted before it opened.
func (b *breaker) forgetFailures() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pos == breakerClosed {
		b.failures = 0
	}
}

// recordFailure counts one cluster-unavailable failure.
func (b *breaker) recordFailure() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pos == breakerHalfOpen {
		// The probe failed, so the breaker reopens for another window. The
		// streak is already past the threshold and stays as it is.
		b.pos = breakerOpen
		b.openUntil = b.now().Add(b.openFor)
		return
	}
	b.failures++
	if b.failures >= b.threshold {
		// The streak reached the threshold, so the breaker opens for the
		// window. A failure that lands while the breaker is already open
		// only lengthens the streak.
		b.pos = breakerOpen
		b.openUntil = b.now().Add(b.openFor)
	}
}

// IsClusterUnavailable reports whether err means the cluster was
// unreachable, timed out or was too busy to answer. It combines the
// binding's own classification, which also feeds the breaker, with a
// failed DuckDB attach (olap.ErrAttach), which does not feed it. The server
// cannot tell a refused attach from an unreachable cluster, and the
// user's credentials were proven at login, so a failed attach counts as
// an unavailable cluster. The HTTP layer maps it to 503.
func IsClusterUnavailable(err error) bool {
	return qdbapi.IsClusterUnavailable(err) || errors.Is(err, olap.ErrAttach)
}
