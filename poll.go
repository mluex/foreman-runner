package main

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mluex/foreman-runner/internal/api"
	"github.com/mluex/foreman-runner/internal/backoff"
)

// throttle gates one poll loop while the server throttles it. Every throttled
// request (429 or 5xx) opens a longer backoff window and is logged once, with
// the status line only; the first success afterwards closes the window and
// logs the recovery.
type throttle struct {
	name string
	b    *backoff.Backoff
	log  io.Writer
}

func newThrottle(name string, base, max time.Duration, log io.Writer) *throttle {
	return &throttle{name: name, b: backoff.New(base, max), log: log}
}

// ready reports whether the loop may send a request now.
func (t *throttle) ready() bool {
	return t.b.Ready()
}

// observe records a request's outcome. It returns true when it has handled
// err - a throttled answer, already logged - and false when err is nil or an
// ordinary failure the caller reports itself.
func (t *throttle) observe(err error) bool {
	if err == nil {
		if failures := t.b.Succeed(); failures > 0 {
			fmt.Fprintf(t.log, "%s: server answers again after %d throttled request(s)\n", t.name, failures)
		}

		return false
	}

	throttled, retryAfter := api.Throttled(err)
	if !throttled {
		return false
	}
	var se *api.StatusError
	errors.As(err, &se) // Throttled only reports a *StatusError
	delay := t.b.Fail(retryAfter)
	fmt.Fprintf(t.log, "%s: server is throttling or failing (%s); backing off %s\n", t.name, se.StatusLine(), delay.Round(100*time.Millisecond))

	return true
}

// cancelWatcher is the runner's one poll for web-requested cancellations. It
// asks for the state of every supervised task in a single batched request
// instead of one request per task, and falls back to per-task status requests
// against a server that predates the batched endpoint.
type cancelWatcher struct {
	interval   time.Duration
	fetchBatch func(taskIDs []string) (map[string]api.TaskState, error)
	fetchOne   func(taskID string) (*api.TaskStatusResponse, error)
	cancel     func(taskID, sessionName string)
	throttle   *throttle
	out        io.Writer
	errOut     io.Writer

	mu      sync.Mutex
	tasks   map[string]string // task id -> session name
	perTask bool              // the server has no batched endpoint
}

// watch starts watching a running task for a cancellation request.
func (w *cancelWatcher) watch(taskID, sessionName string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.tasks == nil {
		w.tasks = make(map[string]string)
	}
	w.tasks[strings.ToLower(taskID)] = sessionName
}

// unwatch stops watching a task, typically because its session ended.
func (w *cancelWatcher) unwatch(taskID string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	delete(w.tasks, strings.ToLower(taskID))
}

// run polls every interval until stop is closed.
func (w *cancelWatcher) run(stop <-chan struct{}) {
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			w.poll()
		}
	}
}

// poll checks every watched task once. A task whose cancellation was requested
// is shut down and dropped from the watch list, so it is cancelled only once.
func (w *cancelWatcher) poll() {
	if !w.throttle.ready() {
		return
	}

	w.mu.Lock()
	ids := make([]string, 0, len(w.tasks))
	for id := range w.tasks {
		ids = append(ids, id)
	}
	perTask := w.perTask
	w.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	sort.Strings(ids)

	if !perTask {
		query := ids
		if len(ids) > api.MaxTaskStateIDs {
			query = nil // an empty list asks for every task in flight
		}
		states, err := w.fetchBatch(query)
		if !errors.Is(err, api.ErrBatchUnsupported) {
			if w.throttle.observe(err) {
				return
			}
			if err != nil {
				fmt.Fprintln(w.errOut, "cancel-poll error:", err)

				return
			}
			for _, id := range ids {
				if states[id].CancelRequested {
					w.trigger(id)
				}
			}

			return
		}

		w.mu.Lock()
		w.perTask = true
		w.mu.Unlock()
		fmt.Fprintln(w.out, "server has no batched task-states endpoint; polling each running task for cancellation")
	}

	for _, id := range ids {
		status, err := w.fetchOne(id)
		if w.throttle.observe(err) {
			return
		}
		if err != nil {
			fmt.Fprintln(w.errOut, "cancel-poll error:", err)

			continue
		}
		if status.CancelRequested {
			w.trigger(id)
		}
	}
}

// trigger shuts a task's session down, unless it was already triggered or the
// task stopped being watched in the meantime.
func (w *cancelWatcher) trigger(taskID string) {
	w.mu.Lock()
	sessionName, watched := w.tasks[taskID]
	delete(w.tasks, taskID)
	w.mu.Unlock()
	if !watched {
		return
	}

	fmt.Fprintf(w.out, "cancellation requested for %s; shutting the session down\n", taskID)
	go w.cancel(taskID, sessionName)
}
