package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/mluex/foreman-runner/internal/enc"
)

const testToken = "fmn_0123456789ab_secretsecretsecretsecretsecretsecretsecr"

// fakeAPI is an in-memory stand-in for the foreman /api/v1 templates API.
type fakeAPI struct {
	t         *testing.T
	mu        sync.Mutex
	e2e       bool
	publicKey string
	templates map[string]map[string]any
	calls     []string
	bodies    []map[string]any
	nextID    int
}

func newFakeAPI(t *testing.T, e2e bool, publicKey string) (*fakeAPI, *httptest.Server) {
	f := &fakeAPI{t: t, e2e: e2e, publicKey: publicKey, templates: map[string]map[string]any{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeAPI) add(tpl map[string]any) {
	f.templates[tpl["id"].(string)] = tpl
}

func (f *fakeAPI) writes() []string {
	var out []string
	for _, c := range f.calls {
		if !strings.HasPrefix(c, "GET ") {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	w.Header().Set("Content-Type", "application/json")

	if r.Header.Get("Authorization") != "Bearer "+testToken {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"Invalid API token."}`))
		return
	}

	var body map[string]any
	if r.Body != nil && (r.Method == http.MethodPost || r.Method == http.MethodPut) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			f.t.Errorf("decode %s %s body: %v", r.Method, r.URL.Path, err)
		}
		f.bodies = append(f.bodies, body)
	}

	id := strings.TrimPrefix(r.URL.Path, "/api/v1/templates/")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/public-key":
		_ = json.NewEncoder(w).Encode(map[string]any{"e2e_enabled": f.e2e, "scheme": "x25519-sealedbox", "public_key": f.publicKey})
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/templates":
		list := []map[string]any{}
		for _, tpl := range f.templates {
			list = append(list, tpl)
		}
		sort.Slice(list, func(i, j int) bool { return list[i]["name"].(string) < list[j]["name"].(string) })
		_ = json.NewEncoder(w).Encode(map[string]any{"templates": list})
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/templates":
		f.nextID++
		body["id"] = fmt.Sprintf("00000000-0000-7000-8000-%012d", f.nextID)
		f.templates[body["id"].(string)] = body
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(body)
	case r.Method == http.MethodPut && f.templates[id] != nil:
		body["id"] = id
		f.templates[id] = body
		_ = json.NewEncoder(w).Encode(body)
	case r.Method == http.MethodDelete && f.templates[id] != nil:
		delete(f.templates, id)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"Template not found."}`))
	}
}

type cliEnv struct {
	dir     string
	keyFile string
	key     enc.Keypair
	vars    map[string]string
}

// newCLIEnv writes a token file and a key file like the export page produces
// and returns the environment the CLI reads them from.
func newCLIEnv(t *testing.T, serverURL string) cliEnv {
	t.Helper()
	secrets := t.TempDir()
	key, err := enc.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}

	tokenFile := filepath.Join(secrets, "token")
	if err := os.WriteFile(tokenFile, []byte(testToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(secrets, "user-key.json")
	keyJSON := fmt.Sprintf(`{"type":"foreman-x25519-key","scheme":"x25519-sealedbox","public_key":%q,"private_key":%q}`, key.PublicKey, key.PrivateKey)
	if err := os.WriteFile(keyFile, []byte(keyJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	return cliEnv{
		dir:     t.TempDir(),
		keyFile: keyFile,
		key:     key,
		vars: map[string]string{
			"FOREMAN_SERVER":     serverURL,
			"FOREMAN_TOKEN_FILE": tokenFile,
			"FOREMAN_KEY_FILE":   keyFile,
		},
	}
}

func (e cliEnv) run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := runTemplates(args, func(name string) string { return e.vars[name] }, &out)
	return out.String(), err
}

func sealFor(t *testing.T, plaintext, publicKey string) string {
	t.Helper()
	sealed, err := enc.SealBase64(plaintext, publicKey)
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

func openWith(t *testing.T, sealed any, key enc.Keypair) string {
	t.Helper()
	s, ok := sealed.(string)
	if !ok {
		t.Fatalf("sealed field is %T, want string", sealed)
	}
	plaintext, err := enc.OpenSealedBase64(s, key.PublicKey, key.PrivateKey)
	if err != nil {
		t.Fatalf("open sealed field: %v", err)
	}
	return plaintext
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestTemplatesPullWritesOneDecryptedFilePerTemplate(t *testing.T) {
	api, srv := newFakeAPI(t, true, "")
	env := newCLIEnv(t, srv.URL)
	api.publicKey = env.key.PublicKey
	api.add(map[string]any{
		"id": "00000000-0000-7000-8000-000000000001", "name": "Review PR",
		"title":  sealFor(t, "Review: the PR", env.key.PublicKey),
		"prompt": sealFor(t, "Review the open PR.\nBe strict.", env.key.PublicKey),
		"agent":  "claude-code", "model": nil, "mode": "plan",
		"default_runner_id": "00000000-0000-7000-8000-0000000000aa", "enc": "x25519-sealedbox",
	})
	api.add(map[string]any{
		"id": "00000000-0000-7000-8000-000000000002", "name": "Plain one",
		"title": nil, "prompt": "Prompt 2\n", "agent": nil, "model": "opus", "mode": nil,
		"default_runner_id": nil, "enc": nil,
	})

	if _, err := env.run(t, "pull", env.dir); err != nil {
		t.Fatalf("pull: %v", err)
	}

	want := "---\n" +
		"id: \"00000000-0000-7000-8000-000000000001\"\n" +
		"name: \"Review PR\"\n" +
		"title: \"Review: the PR\"\n" +
		"agent: \"claude-code\"\n" +
		"mode: \"plan\"\n" +
		"default_runner_id: \"00000000-0000-7000-8000-0000000000aa\"\n" +
		"---\n" +
		"Review the open PR.\nBe strict.\n"
	if got := readFile(t, filepath.Join(env.dir, "review-pr.md")); got != want {
		t.Errorf("review-pr.md =\n%s\nwant\n%s", got, want)
	}

	wantPlain := "---\n" +
		"id: \"00000000-0000-7000-8000-000000000002\"\n" +
		"name: \"Plain one\"\n" +
		"model: \"opus\"\n" +
		"---\n" +
		"Prompt 2\n\n"
	if got := readFile(t, filepath.Join(env.dir, "plain-one.md")); got != wantPlain {
		t.Errorf("plain-one.md =\n%s\nwant\n%s", got, wantPlain)
	}
}

// seedPushFixture puts three sealed templates on the server and a directory
// that creates one, changes one, keeps one and has no file for the third.
func seedPushFixture(t *testing.T) (*fakeAPI, cliEnv) {
	t.Helper()
	api, srv := newFakeAPI(t, true, "")
	env := newCLIEnv(t, srv.URL)
	api.publicKey = env.key.PublicKey
	for i, name := range []string{"Changed", "Kept", "Gone"} {
		api.add(map[string]any{
			"id": fmt.Sprintf("00000000-0000-7000-8000-00000000010%d", i), "name": name,
			"title": nil, "prompt": sealFor(t, "Prompt "+name, env.key.PublicKey),
			"agent": "claude-code", "model": nil, "mode": nil, "default_runner_id": nil, "enc": "x25519-sealedbox",
		})
	}

	writeFile(t, filepath.Join(env.dir, "new.md"), "---\nname: New\ntitle: 'It''s new'\nmode: plan\n---\nPrompt New\n")
	writeFile(t, filepath.Join(env.dir, "changed.md"), "---\nid: \"00000000-0000-7000-8000-000000000100\"\nname: \"Changed\"\nagent: \"claude-code\"\n---\nPrompt Changed, edited\n")
	writeFile(t, filepath.Join(env.dir, "kept.md"), "---\nid: \"00000000-0000-7000-8000-000000000101\"\nname: \"Kept\"\nagent: \"claude-code\"\n---\nPrompt Kept\n")
	return api, env
}

func TestTemplatesPushCreatesUpdatesAndDeletesToMatchTheDirectory(t *testing.T) {
	api, env := seedPushFixture(t)

	if _, err := env.run(t, "push", env.dir, "--apply", "--delete"); err != nil {
		t.Fatalf("push: %v", err)
	}

	// files are worked through in name order: changed.md, kept.md, new.md
	want := []string{
		"PUT /api/v1/templates/00000000-0000-7000-8000-000000000100",
		"POST /api/v1/templates",
		"DELETE /api/v1/templates/00000000-0000-7000-8000-000000000102",
	}
	if got := api.writes(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("writes = %q, want %q", got, want)
	}

	updated, created := api.bodies[0], api.bodies[1]
	if created["enc"] != "x25519-sealedbox" || openWith(t, created["prompt"], env.key) != "Prompt New" || openWith(t, created["title"], env.key) != "It's new" {
		t.Errorf("created body not sealed to the user key: %v", created)
	}
	if created["name"] != "New" || created["mode"] != "plan" || created["agent"] != nil {
		t.Errorf("created body fields = %v", created)
	}
	if openWith(t, updated["prompt"], env.key) != "Prompt Changed, edited" {
		t.Errorf("updated prompt not sealed to the user key: %v", updated)
	}

	if got := readFile(t, filepath.Join(env.dir, "new.md")); !strings.Contains(got, "id: \"00000000-0000-7000-8000-000000000001\"\n") {
		t.Errorf("new.md did not get the created id:\n%s", got)
	}
}

func TestTemplatesPushIsADryRunWithoutApply(t *testing.T) {
	api, env := seedPushFixture(t)
	before := readFile(t, filepath.Join(env.dir, "new.md"))

	out, err := env.run(t, "push", env.dir, "--delete")
	if err != nil {
		t.Fatalf("push: %v", err)
	}

	if got := api.writes(); len(got) != 0 {
		t.Errorf("dry run wrote to the server: %q", got)
	}
	if readFile(t, filepath.Join(env.dir, "new.md")) != before {
		t.Error("dry run changed new.md")
	}
	for _, line := range []string{"create  new.md (New)", "update  changed.md (Changed)", "keep    kept.md (Kept)", `delete  "Gone"`, "dry run"} {
		if !strings.Contains(out, line) {
			t.Errorf("plan output lacks %q:\n%s", line, out)
		}
	}
}

func TestTemplatesPushDeletesOnlyWithTheDeleteFlag(t *testing.T) {
	api, env := seedPushFixture(t)

	out, err := env.run(t, "push", env.dir, "--apply")
	if err != nil {
		t.Fatalf("push: %v", err)
	}

	for _, call := range api.writes() {
		if strings.HasPrefix(call, "DELETE ") {
			t.Errorf("deleted without --delete: %s", call)
		}
	}
	if !strings.Contains(out, `skip    "Gone"`) {
		t.Errorf("output does not say the server-only template was skipped:\n%s", out)
	}
}

func TestTemplatesPullThenPushChangesNothing(t *testing.T) {
	api, env := seedPushFixture(t)
	dir := t.TempDir()

	if _, err := env.run(t, "pull", dir); err != nil {
		t.Fatalf("pull: %v", err)
	}
	if _, err := env.run(t, "push", dir, "--apply", "--delete"); err != nil {
		t.Fatalf("push: %v", err)
	}

	if got := api.writes(); len(got) != 0 {
		t.Errorf("a push right after a pull wrote %q", got)
	}
}

func TestTemplatesWorkInPlaintextWhenE2eIsOff(t *testing.T) {
	api, srv := newFakeAPI(t, false, "")
	env := newCLIEnv(t, srv.URL)
	env.vars["FOREMAN_KEY_FILE"] = filepath.Join(t.TempDir(), "missing.json")
	writeFile(t, filepath.Join(env.dir, "plain.md"), "---\nname: Plain\n---\nPrompt Plain\n")

	if _, err := env.run(t, "push", env.dir, "--apply"); err != nil {
		t.Fatalf("push: %v", err)
	}

	if body := api.bodies[0]; body["prompt"] != "Prompt Plain" || body["enc"] != nil {
		t.Errorf("plaintext push sent %v", body)
	}
}

func TestTemplatesNeverPrintTheTokenOrTheKey(t *testing.T) {
	api, env := seedPushFixture(t)
	var output []string
	collect := func(out string, err error) {
		output = append(output, out)
		if err != nil {
			output = append(output, err.Error())
		}
	}

	collect(env.run(t, "pull", t.TempDir()))
	collect(env.run(t, "push", env.dir, "--apply", "--delete"))
	api.publicKey = sealFor(t, "x", env.key.PublicKey)[:44]
	collect(env.run(t, "push", env.dir))
	env.vars["FOREMAN_TOKEN_FILE"] = env.keyFile
	collect(env.run(t, "pull", t.TempDir()))

	all := strings.Join(output, "\n")
	for name, secret := range map[string]string{"token": testToken, "private key": env.key.PrivateKey} {
		if strings.Contains(all, secret) {
			t.Errorf("the %s appears in the output:\n%s", name, all)
		}
	}
	if !strings.Contains(all, "Invalid API token.") {
		t.Errorf("expected the rejected-token run in the output:\n%s", all)
	}
}
