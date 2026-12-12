// Package backoff spaces out a poll loop's requests while the server throttles
// it: exponential delays with jitter, a server-sent Retry-After taking
// precedence, and a reset on the first success.
package backoff

import (
	"math/rand"
	"sync"
	"time"
)

// maxRetryAfter caps a server-sent Retry-After, so a bogus header cannot park
// a poll loop for hours.
const maxRetryAfter = 15 * time.Minute

// Backoff tracks one poll loop's throttling state. The zero value is not
// usable; create one with New. It is safe for concurrent use.
type Backoff struct {
	base time.Duration
	max  time.Duration
	now  func() time.Time
	rand func() float64

	mu       sync.Mutex
	failures int
	until    time.Time
}

// New returns a Backoff whose first delay is about base and that never waits
// longer than max on its own (a Retry-After may ask for more).
func New(base, max time.Duration) *Backoff {
	if base <= 0 {
		base = time.Second
	}
	if max < base {
		max = base
	}

	return &Backoff{base: base, max: max, now: time.Now, rand: rand.Float64}
}

// Ready reports whether the loop may send its next request, i.e. no backoff
// window is open.
func (b *Backoff) Ready() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	return !b.now().Before(b.until)
}

// Failures is the number of throttled requests since the last success.
func (b *Backoff) Failures() int {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.failures
}

// Fail records a throttled request and opens the next backoff window, which it
// returns. The window doubles with every consecutive failure up to max, with
// jitter drawn from its upper half so several loops do not retry in lockstep.
// A longer retryAfter from the server wins.
func (b *Backoff) Fail(retryAfter time.Duration) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.failures++
	delay := b.max
	if shift := b.failures - 1; shift < 31 {
		if d := b.base << shift; d > 0 && d < b.max {
			delay = d
		}
	}
	delay = delay/2 + time.Duration(b.rand()*float64(delay/2))

	if retryAfter > maxRetryAfter {
		retryAfter = maxRetryAfter
	}
	if retryAfter > delay {
		delay = retryAfter
	}

	b.until = b.now().Add(delay)

	return delay
}

// Succeed closes the backoff window and resets the delay. It returns how many
// throttled requests preceded the success, so the caller can log the recovery
// once.
func (b *Backoff) Succeed() int {
	b.mu.Lock()
	defer b.mu.Unlock()

	failures := b.failures
	b.failures = 0
	b.until = time.Time{}

	return failures
}
