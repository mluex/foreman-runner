package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/crypto/curve25519"

	"github.com/mluex/foreman-runner/internal/config"
	"github.com/mluex/foreman-runner/internal/enc"
	"github.com/mluex/foreman-runner/internal/templatefile"
	"github.com/mluex/foreman-runner/internal/userapi"
)

// cmdTemplates syncs the user's task templates with a directory of Markdown
// files over foreman's REST API (see runTemplates).
func cmdTemplates(args []string) error {
	return runTemplates(args, os.Getenv, os.Stdout)
}

// runTemplates runs "templates pull|push". Sealed fields are opened and sealed
// here with the user's exported X25519 key, so the server never sees template
// plaintext. The API token and the key are read from files or the
// environment and never printed.
func runTemplates(args []string, getenv func(string) string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(`usage: foreman-runner templates <pull|push> <dir> [flags]; see "foreman-runner templates pull -h"`)
	}

	switch args[0] {
	case "pull":
		return templatesPull(args[1:], getenv, out)
	case "push":
		return templatesPush(args[1:], getenv, out)
	default:
		return fmt.Errorf("unknown templates command %q, want pull or push", args[0])
	}
}

// templateOptions are the flags pull and push share.
type templateOptions struct {
	server    string
	tokenFile string
	keyFile   string
	insecure  bool
	dir       string
}

func newTemplateFlags(name string, out io.Writer) (*flag.FlagSet, *templateOptions) {
	opts := &templateOptions{}
	fs := flag.NewFlagSet("templates "+name, flag.ContinueOnError)
	fs.SetOutput(out)
	fs.Usage = func() {
		fmt.Fprintf(out, "usage: foreman-runner templates %s <dir> [flags]\n\nflags:\n", name)
		fs.PrintDefaults()
	}
	fs.StringVar(&opts.server, "server", "", "foreman base URL (default $FOREMAN_SERVER, else server_url of the runner config)")
	fs.StringVar(&opts.tokenFile, "token-file", "", "file holding the personal API token (default $FOREMAN_TOKEN, $FOREMAN_TOKEN_FILE, else ~/.config/foreman/api-token)")
	fs.StringVar(&opts.keyFile, "key-file", "", "exported X25519 key file (default $FOREMAN_KEY, $FOREMAN_KEY_FILE, else ~/.config/foreman/user-key.json)")
	fs.BoolVar(&opts.insecure, "insecure", false, "skip TLS certificate verification (dev/self-signed only)")
	return fs, opts
}

// parseWithDir parses flags before and after the single <dir> argument.
func parseWithDir(fs *flag.FlagSet, opts *templateOptions, args []string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return fmt.Errorf("missing <dir>: usage: foreman-runner %s <dir> [flags]", fs.Name())
	}
	opts.dir = fs.Arg(0)
	if err := fs.Parse(fs.Args()[1:]); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments %q", fs.Args())
	}
	return nil
}

// templateSession is what a pull or push works with: the API client and, once
// needed, the user's key.
type templateSession struct {
	client  *userapi.Client
	opts    *templateOptions
	getenv  func(string) string
	key     *userKey
	keyErr  error
	keyRead bool
}

func newSession(opts *templateOptions, getenv func(string) string) (*templateSession, error) {
	server := firstNonEmpty(opts.server, getenv("FOREMAN_SERVER"))
	if server == "" {
		if cfg, err := config.Load(config.DefaultPath()); err == nil {
			server = cfg.ServerURL
		}
	}
	if server == "" {
		return nil, errors.New("no server: pass --server or set FOREMAN_SERVER")
	}

	token, err := readToken(opts, getenv)
	if err != nil {
		return nil, err
	}

	return &templateSession{client: userapi.New(server, token, opts.insecure), opts: opts, getenv: getenv}, nil
}

// userKey returns the exported X25519 key, read on first use: only sealed
// templates need it.
func (s *templateSession) userKey() (*userKey, error) {
	if !s.keyRead {
		s.key, s.keyErr = readUserKey(s.opts, s.getenv)
		s.keyRead = true
	}
	return s.key, s.keyErr
}

// open turns an API template into plaintext, opening sealed fields.
func (s *templateSession) open(t userapi.Template) (templatefile.Template, error) {
	title, prompt := deref(t.Title), deref(t.Prompt)
	if t.Enc != nil {
		if *t.Enc != userapi.SealingScheme {
			return templatefile.Template{}, fmt.Errorf("template %s is sealed with unknown scheme %q", t.ID, *t.Enc)
		}
		key, err := s.userKey()
		if err != nil {
			return templatefile.Template{}, fmt.Errorf("template %q is sealed, so the key is needed: %w", t.Name, err)
		}
		if title, err = key.open(title); err != nil {
			return templatefile.Template{}, fmt.Errorf("open title of %q: %w", t.Name, err)
		}
		if prompt, err = key.open(prompt); err != nil {
			return templatefile.Template{}, fmt.Errorf("open prompt of %q: %w", t.Name, err)
		}
	}

	return templatefile.Template{
		ID:              t.ID,
		Name:            t.Name,
		Title:           title,
		Agent:           deref(t.Agent),
		Model:           deref(t.Model),
		Mode:            deref(t.Mode),
		DefaultRunnerID: deref(t.DefaultRunnerID),
		Prompt:          prompt,
	}, nil
}

// seal turns plaintext into an API template, sealing title and prompt to key
// when key is set.
func seal(t templatefile.Template, key *userKey) (userapi.Template, error) {
	out := userapi.Template{
		ID:              t.ID,
		Name:            t.Name,
		Title:           ptr(t.Title),
		Prompt:          ptr(t.Prompt),
		Agent:           ptr(t.Agent),
		Model:           ptr(t.Model),
		Mode:            ptr(t.Mode),
		DefaultRunnerID: ptr(t.DefaultRunnerID),
	}
	if key == nil {
		return out, nil
	}

	scheme := userapi.SealingScheme
	out.Enc = &scheme
	var err error
	if out.Prompt, err = key.sealPtr(out.Prompt); err != nil {
		return userapi.Template{}, err
	}
	if out.Title, err = key.sealPtr(out.Title); err != nil {
		return userapi.Template{}, err
	}
	return out, nil
}

func templatesPull(args []string, getenv func(string) string, out io.Writer) error {
	fs, opts := newTemplateFlags("pull", out)
	if err := parseWithDir(fs, opts, args); err != nil {
		return err
	}
	s, err := newSession(opts, getenv)
	if err != nil {
		return err
	}

	remote, err := s.client.ListTemplates()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(opts.dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", opts.dir, err)
	}
	local, err := readTemplateDir(opts.dir)
	if err != nil {
		return err
	}

	byID := map[string]string{}
	taken := map[string]bool{}
	for _, f := range local {
		taken[f.name] = true
		if f.tpl.ID != "" {
			byID[f.tpl.ID] = f.name
		}
	}

	onServer := map[string]bool{}
	for _, r := range remote {
		onServer[r.ID] = true
		tpl, err := s.open(r)
		if err != nil {
			return err
		}
		name, ok := byID[r.ID]
		if !ok {
			name = freeFileName(tpl, taken)
			taken[name] = true
		}
		if err := writeTemplateFile(filepath.Join(opts.dir, name), tpl); err != nil {
			return err
		}
		fmt.Fprintf(out, "wrote %s (%s)\n", name, tpl.Name)
	}

	for _, f := range local {
		if f.tpl.ID != "" && !onServer[f.tpl.ID] {
			fmt.Fprintf(out, "warning: %s has id %s, which is not on the server (deleted there?)\n", f.name, f.tpl.ID)
		}
	}
	fmt.Fprintf(out, "pulled %d template(s) into %s\n", len(remote), opts.dir)
	return nil
}

// pushVerb is what a push does with one template.
type pushVerb string

const (
	verbCreate pushVerb = "create"
	verbUpdate pushVerb = "update"
	verbDelete pushVerb = "delete"
	verbKeep   pushVerb = "keep"
	verbSkip   pushVerb = "skip"
)

// changes reports whether the verb writes to the server.
func (v pushVerb) changes() bool {
	return v == verbCreate || v == verbUpdate || v == verbDelete
}

// pushAction is one step of a push plan.
type pushAction struct {
	verb pushVerb
	file string
	id   string
	tpl  templatefile.Template
	note string // why an update happens when the fields alone do not say
}

func templatesPush(args []string, getenv func(string) string, out io.Writer) error {
	fs, opts := newTemplateFlags("push", out)
	apply := fs.Bool("apply", false, "make the changes; without it push only prints the plan (dry run)")
	deleteMissing := fs.Bool("delete", false, "delete templates on the server that have no file in <dir>")
	if err := parseWithDir(fs, opts, args); err != nil {
		return err
	}
	s, err := newSession(opts, getenv)
	if err != nil {
		return err
	}

	local, err := readTemplateDir(opts.dir)
	if err != nil {
		return err
	}
	key, err := s.sealingKey()
	if err != nil {
		return err
	}
	plan, err := s.planPush(local, key != nil, *deleteMissing)
	if err != nil {
		return err
	}

	changes := 0
	for _, a := range plan {
		fmt.Fprintln(out, a.describe())
		if a.verb.changes() {
			changes++
		}
	}
	if !*apply {
		fmt.Fprintf(out, "dry run: %d change(s) planned, nothing written. run again with --apply to make them.\n", changes)
		return nil
	}

	for _, a := range plan {
		if err := s.applyAction(a, key, opts.dir); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "applied %d change(s)\n", changes)
	return nil
}

// sealingKey returns the key to seal with when the server runs E2E, after
// checking that it is the key the server knows for the user; nil when the
// server takes plaintext.
func (s *templateSession) sealingKey() (*userKey, error) {
	pk, err := s.client.PublicKey()
	if err != nil {
		return nil, err
	}
	if !pk.E2EEnabled {
		return nil, nil
	}
	if pk.PublicKey == nil {
		return nil, errors.New("encryption is on but not set up for this account yet: sign in to the web UI once, then export the key")
	}
	key, err := s.userKey()
	if err != nil {
		return nil, fmt.Errorf("encryption is on, so the key is needed to seal templates: %w", err)
	}
	if key.publicKey != *pk.PublicKey {
		return nil, errors.New("the key file does not belong to the public key the server has for this account: export the key again")
	}
	return key, nil
}

// planPush matches local files to server templates by id: no id means create,
// a changed one update, a server template without a file delete (only with
// --delete, else skip).
func (s *templateSession) planPush(local []localTemplate, sealed, deleteMissing bool) ([]pushAction, error) {
	remote, err := s.client.ListTemplates()
	if err != nil {
		return nil, err
	}
	remoteByID := map[string]userapi.Template{}
	for _, r := range remote {
		remoteByID[r.ID] = r
	}

	var plan []pushAction
	seen := map[string]string{}
	for _, f := range local {
		if f.tpl.ID == "" {
			plan = append(plan, pushAction{verb: verbCreate, file: f.name, tpl: f.tpl})
			continue
		}
		if other, dup := seen[f.tpl.ID]; dup {
			return nil, fmt.Errorf("%s and %s have the same id %s", other, f.name, f.tpl.ID)
		}
		seen[f.tpl.ID] = f.name

		r, ok := remoteByID[f.tpl.ID]
		if !ok {
			return nil, fmt.Errorf("%s has id %s, which is not on the server: remove the id line to create it again", f.name, f.tpl.ID)
		}
		current, err := s.open(r)
		if err != nil {
			return nil, err
		}
		action := pushAction{verb: verbKeep, file: f.name, id: f.tpl.ID, tpl: f.tpl}
		switch {
		case current != f.tpl:
			action.verb = verbUpdate
		case r.Enc != nil && !sealed:
			action.verb, action.note = verbUpdate, "stored sealed, the server now takes plaintext: it will be stored unsealed"
		case r.Enc == nil && sealed:
			action.verb, action.note = verbUpdate, "stored as plaintext, will be sealed"
		}
		plan = append(plan, action)
	}

	for _, r := range remote {
		if _, ok := seen[r.ID]; ok {
			continue
		}
		verb := verbSkip
		if deleteMissing {
			verb = verbDelete
		}
		plan = append(plan, pushAction{verb: verb, id: r.ID, tpl: templatefile.Template{ID: r.ID, Name: r.Name}})
	}
	return plan, nil
}

func (a pushAction) describe() string {
	switch a.verb {
	case verbDelete:
		return fmt.Sprintf("delete  %q (%s)", a.tpl.Name, a.id)
	case verbSkip:
		return fmt.Sprintf("skip    %q (%s): no file; pass --delete to delete it", a.tpl.Name, a.id)
	}
	line := fmt.Sprintf("%-7s %s (%s)", a.verb, a.file, a.tpl.Name)
	if a.note != "" {
		line += ": " + a.note
	}
	return line
}

func (s *templateSession) applyAction(a pushAction, key *userKey, dir string) error {
	switch a.verb {
	case verbCreate:
		body, err := seal(a.tpl, key)
		if err != nil {
			return err
		}
		created, err := s.client.CreateTemplate(body)
		if err != nil {
			return fmt.Errorf("create %s: %w", a.file, err)
		}
		// record the id so the next push updates instead of creating again
		a.tpl.ID = created.ID
		return writeTemplateFile(filepath.Join(dir, a.file), a.tpl)
	case verbUpdate:
		body, err := seal(a.tpl, key)
		if err != nil {
			return err
		}
		if _, err := s.client.UpdateTemplate(body); err != nil {
			return fmt.Errorf("update %s: %w", a.file, err)
		}
	case verbDelete:
		if err := s.client.DeleteTemplate(a.id); err != nil {
			return fmt.Errorf("delete %q: %w", a.tpl.Name, err)
		}
	}
	return nil
}

// localTemplate is a parsed template file in the sync directory.
type localTemplate struct {
	name string
	tpl  templatefile.Template
}

// readTemplateDir parses every *.md file directly in dir, sorted by name.
func readTemplateDir(dir string) ([]localTemplate, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.md"))
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)

	var out []localTemplate
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		tpl, err := templatefile.Parse(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if strings.TrimSpace(tpl.Name) == "" {
			return nil, fmt.Errorf("%s: name is required", path)
		}
		out = append(out, localTemplate{name: filepath.Base(path), tpl: tpl})
	}
	return out, nil
}

func writeTemplateFile(path string, tpl templatefile.Template) error {
	if err := os.WriteFile(path, templatefile.Marshal(tpl), 0o600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// freeFileName picks <slug>.md, or <slug>-<id prefix>.md when another
// template already has that name.
func freeFileName(tpl templatefile.Template, taken map[string]bool) string {
	stem := templatefile.Slug(tpl.Name)
	name := stem + ".md"
	if !taken[name] {
		return name
	}
	suffix := strings.ReplaceAll(tpl.ID, "-", "")
	if len(suffix) > 8 {
		suffix = suffix[len(suffix)-8:]
	}
	return fmt.Sprintf("%s-%s.md", stem, suffix)
}

// userKey is the user's X25519 keypair as exported from the web UI.
type userKey struct {
	publicKey  string
	privateKey string
}

func (k *userKey) open(sealed string) (string, error) {
	if sealed == "" {
		return "", nil
	}
	return enc.OpenSealedBase64(sealed, k.publicKey, k.privateKey)
}

func (k *userKey) sealPtr(plain *string) (*string, error) {
	if plain == nil {
		return nil, nil
	}
	sealed, err := enc.SealBase64(*plain, k.publicKey)
	if err != nil {
		return nil, fmt.Errorf("seal: %w", err)
	}
	return &sealed, nil
}

func readToken(opts *templateOptions, getenv func(string) string) (string, error) {
	if opts.tokenFile == "" {
		if token := strings.TrimSpace(getenv("FOREMAN_TOKEN")); token != "" {
			return token, nil
		}
	}
	path := firstNonEmpty(opts.tokenFile, getenv("FOREMAN_TOKEN_FILE"), defaultSecretPath("api-token"))
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("no API token: pass --token-file or set FOREMAN_TOKEN or FOREMAN_TOKEN_FILE (%w)", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("the token file %s is empty", path)
	}
	return token, nil
}

func readUserKey(opts *templateOptions, getenv func(string) string) (*userKey, error) {
	if opts.keyFile == "" {
		if data := strings.TrimSpace(getenv("FOREMAN_KEY")); data != "" {
			return parseUserKey([]byte(data), "FOREMAN_KEY")
		}
	}
	path := firstNonEmpty(opts.keyFile, getenv("FOREMAN_KEY_FILE"), defaultSecretPath("user-key.json"))
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("no key: export it from the web UI (account -> export encryption key) and pass --key-file or set FOREMAN_KEY_FILE (%w)", err)
	}
	return parseUserKey(data, path)
}

// parseUserKey reads the key file the export page writes, or a bare base64
// private key. The error messages name the source, never its content.
func parseUserKey(data []byte, source string) (*userKey, error) {
	var file struct {
		PublicKey  string `json:"public_key"`
		PrivateKey string `json:"private_key"`
	}
	text := strings.TrimSpace(string(data))
	if strings.HasPrefix(text, "{") {
		if err := json.Unmarshal([]byte(text), &file); err != nil {
			return nil, fmt.Errorf("key in %s is not valid JSON", source)
		}
	} else {
		file.PrivateKey = text
	}

	priv, err := base64.StdEncoding.DecodeString(file.PrivateKey)
	if err != nil || len(priv) != curve25519.ScalarSize {
		return nil, fmt.Errorf("key in %s: private_key must be a base64 32-byte X25519 key", source)
	}
	pub, err := curve25519.X25519(priv, curve25519.Basepoint)
	if err != nil {
		return nil, fmt.Errorf("key in %s: derive public key: %w", source, err)
	}
	key := &userKey{publicKey: base64.StdEncoding.EncodeToString(pub), privateKey: file.PrivateKey}
	if file.PublicKey != "" && file.PublicKey != key.publicKey {
		return nil, fmt.Errorf("key in %s: public_key does not match private_key", source)
	}
	return key, nil
}

func defaultSecretPath(name string) string {
	return filepath.Join(filepath.Dir(config.DefaultPath()), name)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func ptr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
