package main

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mluex/foreman-runner/internal/api"
)

// fakeServer stands in for the foreman API behind a cancelWatcher.
type fakeServer struct {
	mu          sync.Mutex
	batch       bool // the batched endpoint exists
	cancel      map[string]bool
	failWith    error
	batchCalls  int
	singleCalls int
	cancelled   []string
}

func (f *fakeServer) watcher(out *bytes.Buffer) *cancelWatcher {
	return &cancelWatcher{
		interval: time.Second,
		fetchBatch: func(ids []string) (map[string]api.TaskState, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.batchCalls++
			if !f.batch {
				return nil, api.ErrBatchUnsupported
			}
			if f.failWith != nil {
				return nil, f.failWith
			}
			if len(ids) > 100 {
				return nil, &api.StatusError{Op: "task-states failed", Status: "400 Bad Request", Code: http.StatusBadRequest}
			}
			if len(ids) == 0 { // the server answers for every task in flight
				for id := range f.cancel {
					ids = append(ids, id)
				}
			}
			states := map[string]api.TaskState{}
			for _, id := range ids {
				states[id] = api.TaskState{TaskID: id, Status: "running", CancelRequested: f.cancel[id]}
			}
			return states, nil
		},
		fetchOne: func(id string) (*api.TaskStatusResponse, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.singleCalls++
			if f.failWith != nil {
				return nil, f.failWith
			}
			return &api.TaskStatusResponse{Status: "running", CancelRequested: f.cancel[id]}, nil
		},
		cancel: func(id, _ string) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.cancelled = append(f.cancelled, id)
		},
		throttle: newThrottle("cancel-poll", time.Second, time.Minute, out),
		out:      out,
		errOut:   out,
	}
}

func (f *fakeServer) cancelledTasks(t *testing.T, want int) []string {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		f.mu.Lock()
		got := append([]string(nil), f.cancelled...)
		f.mu.Unlock()
		if len(got) >= want || time.Now().After(deadline) {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestCancelWatcherAsksOnceForAllTasks(t *testing.T) {
	srv := &fakeServer{batch: true, cancel: map[string]bool{"b": true}}
	var out bytes.Buffer
	w := srv.watcher(&out)
	w.watch("a", "sa")
	w.watch("B", "sb")
	w.watch("c", "sc")

	w.poll()
	w.poll()

	if srv.batchCalls != 2 || srv.singleCalls != 0 {
		t.Fatalf("batch=%d single=%d, want 2 batched calls and no per-task ones", srv.batchCalls, srv.singleCalls)
	}
	if got := srv.cancelledTasks(t, 1); len(got) != 1 || got[0] != "b" {
		t.Fatalf("cancelled %v, want [b] exactly once", got)
	}
}

func TestCancelWatcherFallsBackToPerTaskPollsOnAnOldServer(t *testing.T) {
	srv := &fakeServer{batch: false, cancel: map[string]bool{"a": true}}
	var out bytes.Buffer
	w := srv.watcher(&out)
	w.watch("a", "sa")
	w.watch("b", "sb")

	w.poll()
	w.poll()

	if srv.batchCalls != 1 {
		t.Fatalf("batched endpoint asked %d times, want once before falling back", srv.batchCalls)
	}
	if srv.singleCalls != 3 { // a+b, then b alone once a is cancelled
		t.Fatalf("per-task calls %d, want 3", srv.singleCalls)
	}
	if got := srv.cancelledTasks(t, 1); len(got) != 1 || got[0] != "a" {
		t.Fatalf("cancelled %v, want [a]", got)
	}
	if strings.Count(out.String(), "no batched task-states endpoint") != 1 {
		t.Fatalf("fallback should be logged once:\n%s", out.String())
	}
}

func TestCancelWatcherIdlesWithoutTasks(t *testing.T) {
	srv := &fakeServer{batch: true}
	var out bytes.Buffer
	w := srv.watcher(&out)
	w.watch("a", "sa")
	w.unwatch("a")

	w.poll()

	if srv.batchCalls != 0 {
		t.Fatal("polled with nothing to watch")
	}
}

func TestCancelWatcherBacksOffWhileThrottled(t *testing.T) {
	srv := &fakeServer{batch: true, failWith: &api.StatusError{Op: "task-states failed", Status: "429 Too Many Requests", Code: http.StatusTooManyRequests}}
	var out bytes.Buffer
	w := srv.watcher(&out)
	w.watch("a", "sa")

	for i := 0; i < 5; i++ {
		w.poll()
	}

	if srv.batchCalls != 1 {
		t.Fatalf("sent %d requests inside the backoff window, want 1", srv.batchCalls)
	}
	if n := strings.Count(out.String(), "backing off"); n != 1 {
		t.Fatalf("throttle logged %d times, want once:\n%s", n, out.String())
	}
}

func TestThrottleLogsRecoveryAndIgnoresOrdinaryErrors(t *testing.T) {
	var out bytes.Buffer
	th := newThrottle("next-task", time.Millisecond, time.Millisecond, &out)

	if th.observe(fmt.Errorf("dial tcp: refused")) {
		t.Fatal("a transport error is not throttling")
	}
	if !th.observe(&api.StatusError{Status: "503 Service Unavailable", Code: http.StatusServiceUnavailable}) {
		t.Fatal("a 503 is throttling")
	}
	if th.observe(nil) {
		t.Fatal("success reported as handled error")
	}
	if !strings.Contains(out.String(), "server answers again after 1 throttled request(s)") {
		t.Fatalf("recovery not logged:\n%s", out.String())
	}
}

func TestCancelWatcherResumesAfterTheBackoffWindow(t *testing.T) {
	srv := &fakeServer{batch: true, cancel: map[string]bool{"a": true}, failWith: &api.StatusError{Op: "task-states failed", Status: "429 Too Many Requests", Code: http.StatusTooManyRequests}}
	var out bytes.Buffer
	w := srv.watcher(&out)
	w.throttle = newThrottle("cancel-poll", time.Millisecond, time.Millisecond, &out)
	w.watch("a", "sa")

	w.poll()
	srv.mu.Lock()
	srv.failWith = nil
	srv.mu.Unlock()
	time.Sleep(5 * time.Millisecond)
	w.poll()

	if got := srv.cancelledTasks(t, 1); len(got) != 1 || got[0] != "a" {
		t.Fatalf("cancelled %v after recovery, want [a]", got)
	}
	if !strings.Contains(out.String(), "cancel-poll: server answers again after 1 throttled request(s)") {
		t.Fatalf("recovery not logged:\n%s", out.String())
	}
}

func TestCancelWatcherKeepsItsPaceOnOrdinaryErrors(t *testing.T) {
	srv := &fakeServer{batch: true, failWith: &api.StatusError{Op: "task-states failed", Status: "403 Forbidden", Code: http.StatusForbidden}}
	var out bytes.Buffer
	w := srv.watcher(&out)
	w.watch("a", "sa")

	w.poll()
	w.poll()

	if srv.batchCalls != 2 {
		t.Fatalf("sent %d requests, want 2: a 403 is no reason to back off", srv.batchCalls)
	}
	if strings.Contains(out.String(), "backing off") {
		t.Fatalf("a 403 opened a backoff window:\n%s", out.String())
	}
}

func TestCancelWatcherAsksForAllTasksWhenThereAreTooManyToList(t *testing.T) {
	srv := &fakeServer{batch: true, cancel: map[string]bool{"t042": true}}
	var out bytes.Buffer
	w := srv.watcher(&out)
	for i := 0; i < 101; i++ {
		w.watch(fmt.Sprintf("t%03d", i), "s")
	}

	w.poll()

	if srv.batchCalls != 1 {
		t.Fatalf("sent %d batched requests, want 1", srv.batchCalls)
	}
	if got := srv.cancelledTasks(t, 1); len(got) != 1 || got[0] != "t042" {
		t.Fatalf("cancelled %v, want [t042]:\n%s", got, out.String())
	}
}

func TestThrottleLogsTheStatusLineOnly(t *testing.T) {
	var out bytes.Buffer
	th := newThrottle("next-task", time.Second, time.Minute, &out)

	th.observe(&api.StatusError{Op: "next-task failed", Status: "429 Too Many Requests", Code: http.StatusTooManyRequests, Detail: "rate limit exceeded for account 42"})

	if !strings.Contains(out.String(), "429 Too Many Requests") || strings.Contains(out.String(), "rate limit exceeded") {
		t.Fatalf("want the status line without the body:\n%s", out.String())
	}
}
