package api

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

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
