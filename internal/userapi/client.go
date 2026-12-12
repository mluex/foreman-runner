// Package userapi is a client for foreman's REST API under /api/v1, which
// agents call with a personal API token on behalf of a user (unlike package
// api, which speaks the runner protocol). It moves templates exactly as the
// server stores them: sealed fields stay sealed, opening and sealing is the
// caller's job.
package userapi

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// SealingScheme is the enc value of fields sealed to the user's X25519 key.
const SealingScheme = "x25519-sealedbox"

// Client talks to a foreman server as the owner of a personal API token.
type Client struct {
	serverURL string
	token     string
	http      *http.Client
}

// New returns a Client. When insecure is set, TLS certificate verification is
// skipped (self-signed dev servers only).
func New(serverURL, token string, insecure bool) *Client {
	transport := &http.Transport{Proxy: http.ProxyFromEnvironment}
	if insecure {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return &Client{
		serverURL: strings.TrimRight(serverURL, "/"),
		token:     token,
		http:      &http.Client{Timeout: 30 * time.Second, Transport: transport},
	}
}

// Template is a task template as the API returns it. With Enc set, Title and
// Prompt are base64 sealed boxes addressed to the user's X25519 key.
type Template struct {
	ID              string  `json:"id,omitempty"`
	Name            string  `json:"name"`
	Title           *string `json:"title"`
	Prompt          *string `json:"prompt"`
	Agent           *string `json:"agent"`
	Model           *string `json:"model"`
	Mode            *string `json:"mode"`
	DefaultRunnerID *string `json:"default_runner_id"`
	Enc             *string `json:"enc"`
}

// PublicKey says how the server wants template fields written.
type PublicKey struct {
	E2EEnabled bool    `json:"e2e_enabled"`
	Scheme     string  `json:"scheme"`
	PublicKey  *string `json:"public_key"`
}

// Error is a non-2xx answer from the server.
type Error struct {
	Status  int
	Message string
	Fields  map[string]string
}

func (e *Error) Error() string {
	msg := fmt.Sprintf("server answered %d: %s", e.Status, e.Message)
	for field, problem := range e.Fields {
		msg += fmt.Sprintf("; %s: %s", field, problem)
	}
	return msg
}

// ListTemplates returns all of the user's templates.
func (c *Client) ListTemplates() ([]Template, error) {
	var out struct {
		Templates []Template `json:"templates"`
	}
	if err := c.do(http.MethodGet, "/api/v1/templates", nil, &out); err != nil {
		return nil, err
	}
	return out.Templates, nil
}

// CreateTemplate creates a template and returns it with its new id.
func (c *Client) CreateTemplate(t Template) (Template, error) {
	t.ID = ""
	var out Template
	err := c.do(http.MethodPost, "/api/v1/templates", t, &out)
	return out, err
}

// UpdateTemplate replaces the template with t.ID.
func (c *Client) UpdateTemplate(t Template) (Template, error) {
	var out Template
	err := c.do(http.MethodPut, "/api/v1/templates/"+url.PathEscape(t.ID), t, &out)
	return out, err
}

// DeleteTemplate deletes the template with the given id.
func (c *Client) DeleteTemplate(id string) error {
	return c.do(http.MethodDelete, "/api/v1/templates/"+url.PathEscape(id), nil, nil)
}

// PublicKey returns the user's X25519 public key and whether E2E is on.
func (c *Client) PublicKey() (PublicKey, error) {
	var out PublicKey
	err := c.do(http.MethodGet, "/api/v1/public-key", nil, &out)
	return out, err
}

func (c *Client) do(method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		body = bytes.NewReader(data)
	}

	req, err := http.NewRequest(method, c.serverURL+path, body)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		// the transport error names the URL, never the headers
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("%s %s: read response: %w", method, path, err)
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		apiErr := &Error{Status: resp.StatusCode}
		var e struct {
			Error  string            `json:"error"`
			Errors map[string]string `json:"errors"`
		}
		if json.Unmarshal(data, &e) == nil && e.Error != "" {
			apiErr.Message, apiErr.Fields = e.Error, e.Errors
		} else {
			apiErr.Message = http.StatusText(resp.StatusCode)
		}
		return fmt.Errorf("%s %s: %w", method, path, apiErr)
	}

	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%s %s: decode response: %w", method, path, err)
	}
	return nil
}
