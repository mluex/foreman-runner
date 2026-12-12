package api

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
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
	for _, code := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
		}))

		_, err := New(srv.URL, false).TaskStates("r1", "tok", priv, []string{"aa"})
		srv.Close()
		if !errors.Is(err, ErrBatchUnsupported) {
			t.Errorf("%d: err %v, want ErrBatchUnsupported", code, err)
		}
	}
}

func TestRetryAfterIsReadInBothForms(t *testing.T) {
	cases := []struct {
		header   string
		min, max time.Duration
	}{
		{"", 0, 0},
		{"120", 2 * time.Minute, 2 * time.Minute},
		{"-5", 0, 0},
		{"soon", 0, 0},
		{time.Now().Add(-time.Minute).UTC().Format(http.TimeFormat), 0, 0},
		{time.Now().Add(90 * time.Second).UTC().Format(http.TimeFormat), 85 * time.Second, 90 * time.Second},
	}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if c.header != "" {
				w.Header().Set("Retry-After", c.header)
			}
			w.WriteHeader(http.StatusTooManyRequests)
		}))

		_, err := New(srv.URL, false).NextTask("r1", "tok")
		srv.Close()
		throttled, retryAfter := Throttled(err)
		if !throttled || retryAfter < c.min || retryAfter > c.max {
			t.Errorf("Retry-After %q: throttled=%v delay %s, want %s..%s", c.header, throttled, retryAfter, c.min, c.max)
		}
	}
}

const (
	taskID    = "019f889c-cfb1-712c-af6e-83c248be9a49"
	sessionID = "2a3310d3-a725-4ef3-bbf4-b9ff5616bf3d"
)

// signedCall is one request a fake server received, with its signature checked.
type signedCall struct {
	path string
	body map[string]any
}

// fakeServer answers every request with status and records the signed calls
// it got, failing the test on a request the runner did not sign.
func fakeServer(t *testing.T, status int) (*Client, ed25519.PrivateKey, *[]signedCall) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	var calls []signedCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		sig, _ := base64.StdEncoding.DecodeString(r.Header.Get("X-Signature"))
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer tok" || !ed25519.Verify(pub, raw, sig) {
			t.Errorf("unsigned or unauthenticated %s %s", r.Method, r.URL.Path)
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("body is not JSON: %s", raw)
		}
		calls = append(calls, signedCall{path: r.URL.Path, body: body})
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"status":"running"}`))
	}))
	t.Cleanup(srv.Close)

	return New(srv.URL, false), priv, &calls
}

func TestReportSessionSendsTheSessionTheTaskStartedIn(t *testing.T) {
	client, priv, calls := fakeServer(t, http.StatusOK)

	if err := client.ReportSession(taskID, "tok", priv, sessionID); err != nil {
		t.Fatalf("report: %v", err)
	}

	if len(*calls) != 1 {
		t.Fatalf("want one call, got %d", len(*calls))
	}
	call := (*calls)[0]
	if call.path != "/api/tasks/"+taskID+"/session" || call.body["resume_session_id"] != sessionID {
		t.Fatalf("unexpected report %s %v", call.path, call.body)
	}
	if call.body["timestamp"] == nil || call.body["nonce"] == nil {
		t.Fatalf("report lacks replay protection: %v", call.body)
	}
}

func TestReportSessionToAServerWithoutTheEndpointIsUnsupported(t *testing.T) {
	client, priv, _ := fakeServer(t, http.StatusNotFound)

	err := client.ReportSession(taskID, "tok", priv, sessionID)

	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("want ErrUnsupported from an old server, got %v", err)
	}
}

func TestReportSessionRefusedForAnotherReasonIsAnError(t *testing.T) {
	client, priv, _ := fakeServer(t, http.StatusConflict)

	err := client.ReportSession(taskID, "tok", priv, sessionID)

	if err == nil || errors.Is(err, ErrUnsupported) {
		t.Fatalf("want a plain error, got %v", err)
	}
}

func TestFinishTaskSendsTheSessionOnlyWhenKnown(t *testing.T) {
	client, priv, calls := fakeServer(t, http.StatusOK)

	if err := client.FinishTask(taskID, "tok", priv, 1, sessionID); err != nil {
		t.Fatal(err)
	}
	if err := client.FinishTask(taskID, "tok", priv, 0, ""); err != nil {
		t.Fatal(err)
	}

	withID, withoutID := (*calls)[0].body, (*calls)[1].body
	if withID["resume_session_id"] != sessionID || withID["exit_code"] != float64(1) {
		t.Fatalf("finish lost the session: %v", withID)
	}
	if _, sent := withoutID["resume_session_id"]; sent {
		t.Fatalf("finish without a session must not send one: %v", withoutID)
	}
}

// finishServer answers /finish the way a foreman server records it: a new
// server knows the interrupted flag, an old one reads only the exit code.
func finishServer(t *testing.T, knowsInterrupted bool) (*Client, ed25519.PrivateKey, *[]signedCall) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	var calls []signedCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		calls = append(calls, signedCall{path: r.URL.Path, body: body})

		status := "failed"
		if body["exit_code"] == float64(0) {
			status = "finished"
		}
		if knowsInterrupted && body["interrupted"] == true {
			status = "interrupted"
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"status": status})
	}))
	t.Cleanup(srv.Close)

	return New(srv.URL, false), priv, &calls
}

func TestReportInterruptedIsRecordedAsInterrupted(t *testing.T) {
	client, priv, calls := finishServer(t, true)

	status, err := client.ReportInterrupted(taskID, "tok", priv, sessionID)
	if err != nil {
		t.Fatal(err)
	}

	if status != "interrupted" {
		t.Fatalf("want the task recorded as interrupted, got %q", status)
	}
	call := (*calls)[0]
	if call.path != "/api/tasks/"+taskID+"/finish" || call.body["resume_session_id"] != sessionID {
		t.Fatalf("unexpected report %s %v", call.path, call.body)
	}
}

func TestReportInterruptedToAnOldServerIsRecordedAsFailed(t *testing.T) {
	client, priv, _ := finishServer(t, false)

	status, err := client.ReportInterrupted(taskID, "tok", priv, sessionID)
	if err != nil {
		t.Fatal(err)
	}

	if status != "failed" {
		t.Fatalf("an old server must record a failure, as before; got %q", status)
	}
}

func TestResumeInterruptedReturnsWhatTheServerResumedAndSkipped(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_, _ = w.Write([]byte(`{"resumed":["` + taskID + `"],"skipped":[{"task_id":"t2","reason":"no session id recorded"}]}`))
	}))
	t.Cleanup(srv.Close)

	got, err := New(srv.URL, false).ResumeInterrupted("r1", "tok", priv)
	if err != nil {
		t.Fatal(err)
	}

	if path != "/api/runners/r1/resume-interrupted" {
		t.Fatalf("unexpected path %s", path)
	}
	want := &ResumeInterruptedResponse{
		Resumed: []string{taskID},
		Skipped: []SkippedTask{{TaskID: "t2", Reason: "no session id recorded"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestResumeInterruptedOnAServerWithoutTheEndpointIsUnsupported(t *testing.T) {
	client, priv, _ := fakeServer(t, http.StatusNotFound)

	_, err := client.ResumeInterrupted("r1", "tok", priv)

	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("want ErrUnsupported from an old server, got %v", err)
	}
}

func TestSignedCallsShareTheStatusErrorOfEveryOtherCall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/session") {
			w.WriteHeader(http.StatusNotFound)

			return
		}
		w.Header().Set("Retry-After", "7")
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "<html><body>maintenance</body></html>")
	}))
	t.Cleanup(srv.Close)
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := New(srv.URL, false)

	_, err = client.ResumeInterrupted("r1", "tok", priv)
	throttled, retryAfter := Throttled(err)
	if !throttled || retryAfter != 7*time.Second {
		t.Fatalf("a throttled signed call must be throttled with its Retry-After, got %v (%v, %s)", err, throttled, retryAfter)
	}
	if errors.Is(err, ErrUnsupported) || strings.Contains(err.Error(), "<") {
		t.Fatalf("unexpected error %q", err)
	}

	err = client.ReportSession(taskID, "tok", priv, sessionID)
	var se *StatusError
	if !errors.Is(err, ErrUnsupported) || !errors.As(err, &se) || se.Code != http.StatusNotFound {
		t.Fatalf("want ErrUnsupported wrapping a 404 StatusError, got %v", err)
	}
	if throttled, _ := Throttled(err); throttled {
		t.Fatalf("a 404 is not throttling: %v", err)
	}
}
