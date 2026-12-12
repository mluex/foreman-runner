package session

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/mluex/foreman-runner/internal/resume"
)

// launchEnv is a private tmux server plus a fake agent that records the argv it
// was started with, so tests observe exactly what the agent received.
type launchEnv struct {
	dir      string
	agent    string
	argvFile string
	logDir   string
}

// newLaunchEnv starts from a private tmux server whose panes run shell. It
// never touches the user's tmux server or the live runner's sessions.
func newLaunchEnv(t *testing.T, shell string) *launchEnv {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}

	// t.TempDir embeds the test name, which can push the tmux socket path past
	// the unix socket length limit
	root, err := os.MkdirTemp("", "fr-launch-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	t.Setenv("TMUX_TMPDIR", root)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	os.Unsetenv("TMUX")
	os.Unsetenv("TMUX_PANE")
	t.Setenv("SHELL", shell)
	// keep the user's zsh config out of the pane; an empty .zshrc also stops
	// zsh's new-user wizard from swallowing the typed command
	t.Setenv("ZDOTDIR", root)
	if err := os.WriteFile(filepath.Join(root, ".zshrc"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// Debian/Ubuntu's global zshrc runs compinit, which asks "insecure
	// directories ... [y/n]?" on hosts with group-writable fpath entries (GitHub
	// runners) and swallows the typed command as the answer
	if err := os.WriteFile(filepath.Join(root, ".zshenv"), []byte("skip_global_compinit=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// registered after RemoveAll so it runs first
	t.Cleanup(func() { _ = exec.Command("tmux", "kill-server").Run() })

	env := &launchEnv{
		dir:      root,
		agent:    filepath.Join(root, "fake-agent"),
		argvFile: filepath.Join(root, "argv"),
		logDir:   filepath.Join(root, "state"),
	}
	script := "#!/bin/sh\nprintf '%s\\0' \"$@\" > " + shellQuote(env.argvFile) + "\n"
	if err := os.WriteFile(env.agent, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	return env
}

func (e *launchEnv) spec(taskID, prompt string) Spec {
	return Spec{
		Name:          "foreman-task-" + taskID,
		TaskID:        taskID,
		Dir:           e.dir,
		Prompt:        prompt,
		ClaudeBin:     e.agent,
		RemoteControl: true,
		LogDir:        e.logDir,
		ExitCodeFile:  filepath.Join(e.logDir, "task-"+taskID+".exit"),
	}
}

// run launches s, waits for the agent to exit, and returns the argv it got.
func (e *launchEnv) run(t *testing.T, s Spec) []string {
	t.Helper()
	argv, _ := e.launch(t, s)

	return argv
}

// launch is run that also returns what Launch reported.
func (e *launchEnv) launch(t *testing.T, s Spec) ([]string, *Result) {
	t.Helper()
	res, err := Launch(s)
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	code, err := waitExitWithin(s.Name, s.ExitCodeFile, 20*time.Second)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if code != 0 {
		t.Fatalf("fake agent exited %d", code)
	}

	data, err := os.ReadFile(e.argvFile)
	if err != nil {
		t.Fatalf("fake agent left no argv: %v", err)
	}

	return strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00"), res
}

func waitExitWithin(name, exitFile string, limit time.Duration) (int, error) {
	done := make(chan struct{})
	var code int
	var err error
	go func() {
		code, err = WaitExit(name, exitFile, 50*time.Millisecond)
		close(done)
	}()
	select {
	case <-done:
		return code, err
	case <-time.After(limit):
		_ = exec.Command("tmux", "kill-session", "-t", name).Run()
		<-done
		return -1, os.ErrDeadlineExceeded
	}
}

// paneShells are the login shells the typed command must work in.
func paneShells(t *testing.T) []string {
	var shells []string
	for _, name := range []string{"bash", "zsh", "sh"} {
		if path, err := exec.LookPath(name); err == nil {
			shells = append(shells, path)
		}
	}
	if len(shells) == 0 {
		t.Skip("no shell found")
	}

	return shells
}

func lastArg(argv []string) string {
	return argv[len(argv)-1]
}

func TestLaunchRefusesAPromptTooLongForOneArgument(t *testing.T) {
	env := newLaunchEnv(t, "/bin/bash")
	s := env.spec("huge", strings.Repeat("x", MaxPromptBytes+1))

	_, err := Launch(s)

	if err == nil || !strings.Contains(err.Error(), "prompt is") {
		t.Fatalf("want a prompt size error, got %v", err)
	}
	assertNoPromptFile(t, env.logDir)
}

func TestLaunchDeliversA100KBPrompt(t *testing.T) {
	env := newLaunchEnv(t, "/bin/bash")
	prompt := strings.Repeat("0123456789abcdef", 100*1024/16)

	argv := env.run(t, env.spec("big", prompt))

	if got := lastArg(argv); got != prompt {
		t.Fatalf("prompt arrived with %d bytes, want %d", len(got), len(prompt))
	}
}

func TestLaunchDeliversSpecialCharactersVerbatimInEveryShell(t *testing.T) {
	prompt := "it's \"quoted\" $HOME ${PATH} $(id) `id` !! !$ \\ back\\slash\n" +
		"second line\ttab\r\n * ? [a] ~ ; & | < > # % ^ {} \u00e9 \u4e2d \U0001F680 \u200d\n\n"

	for _, shell := range paneShells(t) {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			env := newLaunchEnv(t, shell)

			argv := env.run(t, env.spec("special", prompt))

			if got := lastArg(argv); got != prompt {
				t.Fatalf("prompt changed on the way:\n got %q\nwant %q", got, prompt)
			}
		})
	}
}

func TestLaunchKeepsAPromptThatLooksLikeAFlagAsThePrompt(t *testing.T) {
	for _, prompt := range []string{"--help", "-p explain", "/clear the cache"} {
		t.Run(prompt, func(t *testing.T) {
			env := newLaunchEnv(t, "/bin/bash")

			argv := env.run(t, env.spec("flaglike", prompt))

			if len(argv) < 2 || argv[len(argv)-2] != "--" || lastArg(argv) != prompt {
				t.Fatalf("want the prompt behind an end-of-options marker, got %q", argv)
			}
		})
	}
}

func TestLaunchKeepsTheRemoteControlNameShortAndOnTheCommandLine(t *testing.T) {
	cases := map[string]struct {
		title string
		want  string
	}{
		"empty title falls back to the session": {"", "foreman-task-title"},
		"long title is capped":                  {strings.Repeat("ä", 20000), strings.Repeat("ä", maxSessionNameRunes)},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env := newLaunchEnv(t, "/bin/bash")
			s := env.spec("title", "do it")
			s.SessionName = tc.title

			argv := env.run(t, s)

			idx := indexOf(argv, "--remote-control")
			if idx < 0 || argv[idx+1] != tc.want {
				t.Fatalf("want --remote-control with %d runes, got %v", len([]rune(tc.want)), argv[:min(len(argv), idx+2)])
			}
		})
	}
}

func TestLaunchLeavesNoPromptFileBehind(t *testing.T) {
	env := newLaunchEnv(t, "/bin/bash")
	s := env.spec("cleanup", "secret plan")

	env.run(t, s)

	assertNoPromptFile(t, env.logDir)
}

func TestLaunchRemovesThePromptFileWhenTheLaunchFails(t *testing.T) {
	env := newLaunchEnv(t, "/bin/bash")
	s := env.spec("clash", "secret plan")
	// a live session of the same name makes the launch fail part-way
	if out, err := exec.Command("tmux", "new-session", "-d", "-s", s.Name).CombinedOutput(); err != nil {
		t.Fatalf("pre-create session: %v: %s", err, out)
	}

	if _, err := Launch(s); err == nil {
		t.Fatal("expected the launch to fail on the session clash")
	}

	assertNoPromptFile(t, env.logDir)
}

func assertNoPromptFile(t *testing.T, logDir string) {
	t.Helper()
	matches, _ := filepath.Glob(filepath.Join(logDir, "*.prompt"))
	if len(matches) > 0 {
		t.Fatalf("prompt file left behind: %v", matches)
	}
}

func TestLaunchResumesWithoutStagingAPrompt(t *testing.T) {
	env := newLaunchEnv(t, "/bin/bash")
	s := env.spec("resume", "original prompt")
	s.ResumeSessionID = "2a3310d3-a725-4ef3-bbf4-b9ff5616bf3d"

	argv, res := env.launch(t, s)

	if n := len(argv); n < 2 || argv[n-2] != "--resume" || argv[n-1] != s.ResumeSessionID {
		t.Fatalf("want a plain --resume <id> launch, got %q", argv)
	}
	if indexOf(argv, "--session-id") >= 0 {
		t.Fatalf("a resume keeps its session and must not assign a new one: %q", argv)
	}
	if res.SessionID != s.ResumeSessionID {
		t.Fatalf("want the resumed session reported, got %q", res.SessionID)
	}
	if indexOf(argv, "original prompt") >= 0 {
		t.Fatalf("a resume must not submit the prompt: %q", argv)
	}
	assertNoPromptFile(t, env.logDir)
}

var uuidV4 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestLaunchStartsAFreshSessionUnderANewSessionID(t *testing.T) {
	env := newLaunchEnv(t, "/bin/bash")

	argv, res := env.launch(t, env.spec("fresh", "do it"))

	idx := indexOf(argv, "--session-id")
	if idx < 0 || idx+1 >= len(argv) {
		t.Fatalf("want --session-id <uuid>, got %q", argv)
	}
	if id := argv[idx+1]; !uuidV4.MatchString(id) || res.SessionID != id {
		t.Fatalf("want a random v4 uuid reported as the session, got %q (reported %q)", id, res.SessionID)
	}
	if idx > indexOf(argv, "--") {
		t.Fatalf("--session-id must come before the prompt: %q", argv)
	}
}

func TestLaunchRecordsTheAssignedSessionForThisTaskOnly(t *testing.T) {
	env := newLaunchEnv(t, "/bin/bash")

	_, res := env.launch(t, env.spec("recorded", "do it"))
	_, other := env.launch(t, env.spec("other", "do it"))

	if !resume.Recorded(res.LogFile, res.SessionID) {
		t.Fatalf("session %s is not in the task's record, so it could never be resumed", res.SessionID)
	}
	if resume.Recorded(res.LogFile, other.SessionID) {
		t.Fatal("another task's session must not count as this task's")
	}
}
