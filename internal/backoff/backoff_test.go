package backoff

import (
	"testing"
	"time"
)

func fixed(b *Backoff, now *time.Time, jitter float64) {
	b.now = func() time.Time { return *now }
	b.rand = func() float64 { return jitter }
}

func TestFailDoublesUpToMax(t *testing.T) {
	now := time.Unix(1000, 0)
	b := New(2*time.Second, 30*time.Second)
	fixed(b, &now, 1) // top of the jitter range: the full window

	want := []time.Duration{2, 4, 8, 16, 30, 30}
	for i, w := range want {
		if got := b.Fail(0); got != w*time.Second {
			t.Fatalf("failure %d: delay %s, want %s", i+1, got, w*time.Second)
		}
	}
}

func TestJitterStaysInUpperHalf(t *testing.T) {
	now := time.Unix(1000, 0)
	b := New(8*time.Second, time.Minute)
	fixed(b, &now, 0)

	if got := b.Fail(0); got != 4*time.Second {
		t.Fatalf("delay %s, want 4s (half of the 8s window)", got)
	}
}

func TestRetryAfterWins(t *testing.T) {
	now := time.Unix(1000, 0)
	b := New(time.Second, 10*time.Second)
	fixed(b, &now, 1)

	if got := b.Fail(2 * time.Minute); got != 2*time.Minute {
		t.Fatalf("delay %s, want the 2m Retry-After", got)
	}
	if got := b.Fail(24 * time.Hour); got != maxRetryAfter {
		t.Fatalf("delay %s, want the capped %s", got, maxRetryAfter)
	}
}

func TestReadyAndSucceed(t *testing.T) {
	now := time.Unix(1000, 0)
	b := New(4*time.Second, time.Minute)
	fixed(b, &now, 1)

	if !b.Ready() {
		t.Fatal("a fresh backoff must be ready")
	}
	b.Fail(0)
	b.Fail(0)
	if b.Ready() {
		t.Fatal("ready inside the backoff window")
	}
	now = now.Add(8 * time.Second)
	if !b.Ready() {
		t.Fatal("not ready after the window passed")
	}
	if got := b.Succeed(); got != 2 {
		t.Fatalf("Succeed reported %d failures, want 2", got)
	}
	if b.Failures() != 0 {
		t.Fatal("failures not reset")
	}
	if got := b.Fail(0); got != 4*time.Second {
		t.Fatalf("delay after reset %s, want the base 4s", got)
	}
}
