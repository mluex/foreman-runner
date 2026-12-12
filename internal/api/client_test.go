package api

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestThrottledHTMLAnswerIsAStatusErrorWithoutTheBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "42")
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, "<!DOCTYPE html><html><body><h1>429 Too Many Requests</h1></body></html>")
	}))
	defer srv.Close()

	_, err := New(srv.URL, false).NextTask("r1", "tok")
	throttled, retryAfter := Throttled(err)
	if !throttled {
		t.Fatalf("err %v not reported as throttled", err)
	}
	if retryAfter != 42*time.Second {
		t.Fatalf("retry-after %s, want 42s", retryAfter)
	}
	if strings.Contains(err.Error(), "<") {
		t.Fatalf("error message carries the HTML page: %q", err)
	}
}

func TestServerErrorIsThrottledButClientErrorIsNot(t *testing.T) {
	code := http.StatusBadGateway
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(code)
		_, _ = io.WriteString(w, `{"error":"nope"}`)
	}))
	defer srv.Close()
	client := New(srv.URL, false)

	if _, err := client.TaskStatus("t1", "tok"); !isThrottled(err) {
		t.Fatalf("502 not throttled: %v", err)
	}
	code = http.StatusForbidden
	_, err := client.TaskStatus("t1", "tok")
	if isThrottled(err) {
		t.Fatalf("403 must not count as throttling: %v", err)
	}
	if !strings.Contains(err.Error(), "nope") {
		t.Fatalf("JSON error detail lost: %v", err)
	}
}

func isThrottled(err error) bool {
	throttled, _ := Throttled(err)
	return throttled
}

func TestTaskStatesSendsASignedListAndMapsTheAnswer(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/runners/r1/task-states" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		sig, _ := base64.StdEncoding.DecodeString(r.Header.Get("X-Signature"))
		if !ed25519.Verify(pub, body, sig) {
			t.Error("body signature does not verify")
		}
		var req struct {
			TaskIDs   []string `json:"task_ids"`
			Timestamp string   `json:"timestamp"`
		}
		_ = json.Unmarshal(body, &req)
		if len(req.TaskIDs) != 2 || req.Timestamp == "" {
			t.Errorf("unexpected request body %s", body)
		}
		_, _ = io.WriteString(w, `{"tasks":[{"task_id":"AA","status":"running","cancel_requested":true},{"task_id":"bb","status":"running","cancel_requested":false}],"server_time":"x"}`)
	}))
	defer srv.Close()

	states, err := New(srv.URL, false).TaskStates("r1", "tok", priv, []string{"aa", "bb"})
	if err != nil {
		t.Fatal(err)
	}
	if !states["aa"].CancelRequested || states["bb"].CancelRequested || len(states) != 2 {
		t.Fatalf("unexpected states %+v", states)
	}
}

func TestTaskStatesOnAnOldServerIsUnsupported(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(nil)
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()

	_, err := New(srv.URL, false).TaskStates("r1", "tok", priv, []string{"aa"})
	if !errors.Is(err, ErrBatchUnsupported) {
		t.Fatalf("err %v, want ErrBatchUnsupported", err)
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	cases := map[string]time.Duration{
		"":                              0,
		"120":                           2 * time.Minute,
		"-5":                            0,
		"soon":                          0,
		"Sat, 12 Dec 2026 10:01:30 GMT": 90 * time.Second,
		"Sat, 12 Dec 2026 09:59:00 GMT": 0,
	}
	for in, want := range cases {
		if got := parseRetryAfter(in, now); got != want {
			t.Errorf("parseRetryAfter(%q) = %s, want %s", in, got, want)
		}
	}
}
