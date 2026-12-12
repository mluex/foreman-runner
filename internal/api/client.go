// Package api is a thin client for the foreman server's runner endpoints.
package api

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Client talks to a foreman server.
type Client struct {
	ServerURL string
	HTTP      *http.Client
}

// New returns a Client for serverURL. When insecure is set, TLS certificate
// verification is skipped (for local dev with self-signed certs only).
func New(serverURL string, insecure bool) *Client {
	transport := &http.Transport{}
	if insecure {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return &Client{
		ServerURL: strings.TrimRight(serverURL, "/"),
		HTTP:      &http.Client{Timeout: 30 * time.Second, Transport: transport},
	}
}

// EnrollRequest is the body of POST /api/runners/enroll.
type EnrollRequest struct {
	Code            string `json:"code"`
	RunnerPubKey    string `json:"runner_pubkey"`               // base64, 32 bytes (Ed25519)
	RunnerEncPubKey string `json:"runner_enc_pubkey,omitempty"` // base64, 32 bytes (X25519)
	Hostname        string `json:"hostname"`
	OS              string `json:"os"`
	Arch            string `json:"arch"`
	NameHint        string `json:"name_hint,omitempty"`
}

// EnrollResponse is the server's reply to a successful enrollment.
type EnrollResponse struct {
	RunnerID      string `json:"runner_id"`
	APIToken      string `json:"api_token"`
	UserPubKey    string `json:"user_pubkey"`     // base64, 32 bytes (Ed25519)
	UserEncPubKey string `json:"user_enc_pubkey"` // base64, 32 bytes (X25519)
	ServerTime    string `json:"server_time"`
}

// Enroll registers this runner with the server.
func (c *Client) Enroll(req EnrollRequest) (*EnrollResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}

	httpReq, err := http.NewRequest(http.MethodPost, c.ServerURL+"/api/runners/enroll", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("enroll request: %w", err)
	}
	defer resp.Body.Close()

	data, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		return nil, newStatusError("server rejected enrollment", resp, data)
	}

	var out EnrollResponse
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return &out, nil
}

// Agent is a coding agent the runner reports as available.
type Agent struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Path    string `json:"path"`
	AuthOK  bool   `json:"auth_ok"`
}

// System carries lightweight host metrics.
type System struct {
	Load1     float64 `json:"load1"`
	MemFreeMB int64   `json:"mem_free_mb"`
}

// HeartbeatRequest is the body of POST /api/runners/heartbeat.
type HeartbeatRequest struct {
	RunnerID  string  `json:"runner_id"`
	Timestamp string  `json:"timestamp"`
	Nonce     string  `json:"nonce"`
	EncPubKey string  `json:"enc_pubkey,omitempty"` // base64 X25519 public key, so the server can pick up runners enrolled before E2E
	Agents    []Agent `json:"agents"`
	System    System  `json:"system"`
}

// HeartbeatResponse is the server's reply; UserPubKey lets the runner pick up
// owner key rotations.
type HeartbeatResponse struct {
	UserPubKey    string `json:"user_pubkey"`
	UserEncPubKey string `json:"user_enc_pubkey"`
	ServerTime    string `json:"server_time"`
}

// Heartbeat sends a signed heartbeat. The body is signed with the runner's
// Ed25519 private key and the exact signed bytes are sent verbatim.
func (c *Client) Heartbeat(token string, privKey ed25519.PrivateKey, req HeartbeatRequest) (*HeartbeatResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}

	httpReq, err := http.NewRequest(http.MethodPost, c.ServerURL+"/api/runners/heartbeat", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("X-Signature", base64.StdEncoding.EncodeToString(ed25519.Sign(privKey, body)))

	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("heartbeat request: %w", err)
	}
	defer resp.Body.Close()

	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, newStatusError("heartbeat rejected", resp, data)
	}

	var out HeartbeatResponse
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return &out, nil
}

// NextTaskResponse is a claimed task: the exact signed payload bytes and the
// detached signature to verify against the owner's public key.
//
// A resumed task carries the agent session to reopen and the last log sequence
// the server stored, so the new session's output continues the task's log.
type NextTaskResponse struct {
	TaskID          string `json:"task_id"`
	Payload         string `json:"payload"`
	Signature       string `json:"signature"`
	ResumeSessionID string `json:"resume_session_id"`
	LastLogSeq      int    `json:"last_log_seq"`
}

// TaskPayload is the parsed canonical task payload. Optional fields are empty
// strings when the payload carried null.
type TaskPayload struct {
	TaskID   string `json:"task_id"`
	RunnerID string `json:"runner_id"`
	Agent    string `json:"agent"`
	Model    string `json:"model"`
	Mode     string `json:"mode"`
	Prompt   string `json:"prompt"`
	Title    string `json:"title"`
	Enc      string `json:"enc"` // "" or "x25519-sealedbox"; when set, prompt/title are base64 sealed boxes
}

// NextTask claims the next pending task for the runner, or returns (nil, nil)
// when the queue is empty. It tells the server this runner can resume a task,
// which is what makes the server hand out resumed tasks at all.
func (c *Client) NextTask(runnerID, token string) (*NextTaskResponse, error) {
	httpReq, err := http.NewRequest(http.MethodGet, c.ServerURL+"/api/runners/"+runnerID+"/next-task?resume=1", nil)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)

	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("next-task request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}

	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, newStatusError("next-task failed", resp, data)
	}

	var out NextTaskResponse
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return &out, nil
}

// TaskStatusResponse reports a task's current server-side status, whether the
// operator has requested its cancellation, and what a runner needs to resume
// the task's log stream after a restart: the last sequence the server stored
// and whether chunks are sealed.
type TaskStatusResponse struct {
	Status          string `json:"status"`
	CancelRequested bool   `json:"cancel_requested"`
	LastLogSeq      int    `json:"last_log_seq"`
	Enc             string `json:"enc"`
}

// Active reports whether the server still considers the task in flight, which
// is what makes an orphaned session worth adopting.
func (r *TaskStatusResponse) Active() bool {
	return r.Status == "running" || r.Status == "cancelling"
}

// TaskStatus fetches the current status of a task. It is a lightweight
// bearer-authenticated poll (no signed body) the runner uses to notice a
// cancellation requested from the web UI while a task is running.
func (c *Client) TaskStatus(taskID, token string) (*TaskStatusResponse, error) {
	httpReq, err := http.NewRequest(http.MethodGet, c.ServerURL+"/api/tasks/"+taskID+"/status", nil)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)

	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("task-status request: %w", err)
	}
	defer resp.Body.Close()

	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, newStatusError("task-status failed", resp, data)
	}

	var out TaskStatusResponse
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return &out, nil
}

// LatestVersion returns the tag name of the latest published runner release,
// as reported by the runner's own server.
func (c *Client) LatestVersion(token string) (string, error) {
	httpReq, err := http.NewRequest(http.MethodGet, c.ServerURL+"/api/runners/latest-version", nil)
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)

	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("latest-version request: %w", err)
	}
	defer resp.Body.Close()

	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", newStatusError("latest-version failed", resp, data)
	}

	var out struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", fmt.Errorf("decode response: %w", err)
	}
	return out.Version, nil
}

// DownloadAsset streams a release asset through the server's /dl proxy, which
// redirects to the matching asset of the latest release. The caller must close
// the returned body. A dedicated client with a generous timeout is used so a
// multi-megabyte binary is not cut off by the short API timeout.
func (c *Client) DownloadAsset(asset string) (io.ReadCloser, error) {
	httpReq, err := http.NewRequest(http.MethodGet, c.ServerURL+"/dl/"+asset, nil)
	if err != nil {
		return nil, err
	}

	dl := &http.Client{Timeout: 5 * time.Minute, Transport: c.HTTP.Transport}
	resp, err := dl.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", asset, err)
	}
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		return nil, newStatusError("download "+asset+" failed", resp, data)
	}
	return resp.Body, nil
}

// RejectTask marks a claimed task rejected (e.g. after a failed signature check).
func (c *Client) RejectTask(taskID, token string, privKey ed25519.PrivateKey, reason string) error {
	return c.postSigned(c.ServerURL+"/api/tasks/"+taskID+"/reject", token, privKey, map[string]any{
		"reason":    reason,
		"timestamp": time.Now().UTC().Format(time.RFC3339),
		"nonce":     newNonce(),
	})
}

// ErrUnsupported marks a call the server does not know: an older server
// answers a new endpoint with 404.
var ErrUnsupported = errors.New("not supported by this server")

// ReportSession tells the server which agent session a task runs in, as soon
// as the task has started, so the task stays resumable however it ends. A
// server from before this call answers 404, reported as ErrUnsupported; the
// session then reaches it with FinishTask only.
func (c *Client) ReportSession(taskID, token string, privKey ed25519.PrivateKey, sessionID string) error {
	return unsupportedOn404(c.postSigned(c.ServerURL+"/api/tasks/"+taskID+"/session", token, privKey, map[string]any{
		"resume_session_id": sessionID,
		"timestamp":         time.Now().UTC().Format(time.RFC3339),
		"nonce":             newNonce(),
	}))
}

// unsupportedOn404 marks a signed call an older server answered with 404 as
// ErrUnsupported.
func unsupportedOn404(err error) error {
	var se *StatusError
	if errors.As(err, &se) && se.Code == http.StatusNotFound {
		return fmt.Errorf("%w: %w", ErrUnsupported, err)
	}

	return err
}

// FinishTask reports the agent's exit code for a running task, along with the
// agent session it ran in when the runner found one (empty: none).
func (c *Client) FinishTask(taskID, token string, privKey ed25519.PrivateKey, exitCode int, resumeSessionID string) error {
	body := map[string]any{
		"exit_code": exitCode,
		"timestamp": time.Now().UTC().Format(time.RFC3339),
		"nonce":     newNonce(),
	}
	if resumeSessionID != "" {
		body["resume_session_id"] = resumeSessionID
	}

	return c.postSigned(c.ServerURL+"/api/tasks/"+taskID+"/finish", token, privKey, body)
}

// ReportInterrupted closes out a task whose session vanished without an exit
// code - the machine rebooted under it - and returns the status the server
// recorded. It is a finish with exit code 1 and the interrupted flag: a server
// that knows the flag records the task as interrupted, an older one reads only
// the exit code and records a failure, as it always did.
func (c *Client) ReportInterrupted(taskID, token string, privKey ed25519.PrivateKey, resumeSessionID string) (string, error) {
	body := map[string]any{
		"exit_code":   1,
		"interrupted": true,
		"timestamp":   time.Now().UTC().Format(time.RFC3339),
		"nonce":       newNonce(),
	}
	if resumeSessionID != "" {
		body["resume_session_id"] = resumeSessionID
	}

	var out struct {
		Status string `json:"status"`
	}
	if err := c.postSignedFor(c.ServerURL+"/api/tasks/"+taskID+"/finish", token, privKey, body, &out); err != nil {
		return "", err
	}

	return out.Status, nil
}

// SkippedTask is an interrupted task the server did not resume, and why.
type SkippedTask struct {
	TaskID string `json:"task_id"`
	Reason string `json:"reason"`
}

// ResumeInterruptedResponse lists the interrupted tasks the server sent back
// to the runner and the ones it left alone.
type ResumeInterruptedResponse struct {
	Resumed []string      `json:"resumed"`
	Skipped []SkippedTask `json:"skipped"`
}

// ResumeInterrupted asks the server to resume every interrupted task of this
// runner, the same action as "resume all" in the web UI. The resumed tasks
// then arrive as ordinary claims. A server from before interrupted tasks
// answers 404, reported as ErrUnsupported.
func (c *Client) ResumeInterrupted(runnerID, token string, privKey ed25519.PrivateKey) (*ResumeInterruptedResponse, error) {
	var out ResumeInterruptedResponse
	err := c.postSignedFor(c.ServerURL+"/api/runners/"+runnerID+"/resume-interrupted", token, privKey, map[string]any{
		"timestamp": time.Now().UTC().Format(time.RFC3339),
		"nonce":     newNonce(),
	}, &out)
	if err != nil {
		return nil, unsupportedOn404(err)
	}

	return &out, nil
}

// SendLog appends a captured log chunk for a task. Chunks are keyed by a
// per-task monotonic seq; the server dedups on (task, seq), so resending a seq
// is idempotent.
func (c *Client) SendLog(taskID, token string, privKey ed25519.PrivateKey, seq int, chunk string) error {
	return c.postSigned(c.ServerURL+"/api/tasks/"+taskID+"/logs", token, privKey, map[string]any{
		"seq":       seq,
		"chunk":     chunk,
		"timestamp": time.Now().UTC().Format(time.RFC3339),
		"nonce":     newNonce(),
	})
}

// TaskState is one task's entry in a batched task-states answer.
type TaskState struct {
	TaskID          string `json:"task_id"`
	Status          string `json:"status"`
	CancelRequested bool   `json:"cancel_requested"`
}

// MaxTaskStateIDs is the most task ids the server takes in one TaskStates
// request; an empty list asks for all of the runner's tasks in flight instead.
const MaxTaskStateIDs = 100

// ErrBatchUnsupported is returned by TaskStates when the server predates the
// batched endpoint; the caller falls back to one TaskStatus call per task.
var ErrBatchUnsupported = errors.New("server has no batched task-states endpoint")

// TaskStates fetches the status and cancel flag of several of the runner's
// tasks in one signed request, keyed by task id. Tasks the server does not know
// for this runner are absent from the map.
func (c *Client) TaskStates(runnerID, token string, privKey ed25519.PrivateKey, taskIDs []string) (map[string]TaskState, error) {
	if taskIDs == nil {
		taskIDs = []string{}
	}
	body, err := json.Marshal(map[string]any{
		"task_ids":  taskIDs,
		"timestamp": time.Now().UTC().Format(time.RFC3339),
		"nonce":     newNonce(),
	})
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}

	httpReq, err := http.NewRequest(http.MethodPost, c.ServerURL+"/api/runners/"+runnerID+"/task-states", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("X-Signature", base64.StdEncoding.EncodeToString(ed25519.Sign(privKey, body)))

	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("task-states request: %w", err)
	}
	defer resp.Body.Close()

	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return nil, ErrBatchUnsupported
	}
	if resp.StatusCode != http.StatusOK {
		return nil, newStatusError("task-states failed", resp, data)
	}

	var out struct {
		Tasks []TaskState `json:"tasks"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	states := make(map[string]TaskState, len(out.Tasks))
	for _, st := range out.Tasks {
		states[strings.ToLower(st.TaskID)] = st
	}
	return states, nil
}

func (c *Client) postSigned(url, token string, privKey ed25519.PrivateKey, payload any) error {
	return c.postSignedFor(url, token, privKey, payload, nil)
}

// postSignedFor sends a signed call and decodes the server's reply into out,
// unless out is nil.
func (c *Client) postSignedFor(url, token string, privKey ed25519.PrivateKey, payload any, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode request: %w", err)
	}

	httpReq, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("X-Signature", base64.StdEncoding.EncodeToString(ed25519.Sign(privKey, body)))

	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return fmt.Errorf("request %s: %w", url, err)
	}
	defer resp.Body.Close()

	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return newStatusError("request rejected", resp, data)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	}
	return nil
}

func newNonce() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return base64.StdEncoding.EncodeToString(b)
}

// serverError extracts the "error" field from a JSON error body, falling back
// to the raw payload.
func serverError(data []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(data, &e); err == nil && e.Error != "" {
		return e.Error
	}
	text := strings.TrimSpace(string(data))
	// shared hosting answers throttling and gateway errors with an HTML page;
	// it says nothing the status line does not and floods the journal
	if looksLikeHTML(text) {
		return "(html error page omitted)"
	}
	if len(text) > maxErrorBody {
		text = text[:maxErrorBody] + "..."
	}
	return text
}

// maxErrorBody bounds how much of a non-JSON error body ends up in a log line.
const maxErrorBody = 200

func looksLikeHTML(text string) bool {
	lower := strings.ToLower(text[:min(len(text), 512)])

	return strings.HasPrefix(lower, "<!doctype html") || strings.HasPrefix(lower, "<html") || strings.Contains(lower, "<body")
}

// StatusError is a non-success HTTP answer. Callers use it to tell throttling
// and server trouble, which warrant backing off, from requests that are wrong.
type StatusError struct {
	Op         string
	Status     string
	Code       int
	RetryAfter time.Duration // zero when the server sent no usable Retry-After
	Detail     string
}

func (e *StatusError) Error() string {
	if e.Detail == "" {
		return e.StatusLine()
	}
	return fmt.Sprintf("%s: %s", e.StatusLine(), e.Detail)
}

// StatusLine is the error without the server's body, e.g. for log lines that
// repeat while the server throttles.
func (e *StatusError) StatusLine() string {
	return fmt.Sprintf("%s (%s)", e.Op, e.Status)
}

// Throttled reports whether the server asked the runner to slow down (429) or
// failed on its side (5xx); both call for backing off rather than retrying at
// the normal pace.
func (e *StatusError) Throttled() bool {
	return e.Code == http.StatusTooManyRequests || e.Code >= 500
}

// Throttled reports whether err is a throttling or server-side failure and the
// delay the server asked for, if any.
func Throttled(err error) (bool, time.Duration) {
	var se *StatusError
	if errors.As(err, &se) && se.Throttled() {
		return true, se.RetryAfter
	}
	return false, 0
}

func newStatusError(op string, resp *http.Response, data []byte) *StatusError {
	return &StatusError{
		Op:         op,
		Status:     resp.Status,
		Code:       resp.StatusCode,
		RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
		Detail:     serverError(data),
	}
}

// parseRetryAfter reads a Retry-After header in either of its forms, delay
// seconds or an HTTP date. Anything unusable yields zero.
func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if secs, err := strconv.Atoi(value); err == nil {
		if secs < 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil && at.After(now) {
		return at.Sub(now)
	}
	return 0
}
