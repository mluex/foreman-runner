// Package session launches a coding-agent run inside a detached tmux session
// and wires up log capture. It is the core of the foreman runner: the server
// hands it a task, this package turns it into a live, observable process.
package session

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mluex/foreman-runner/internal/resume"
)

// Spec describes a single agent run to launch.
type Spec struct {
	// Name is the tmux session name, e.g. "foreman-task-<uuid>".
	Name string
	// TaskID is exposed to the agent as FOREMAN_TASK_ID.
	TaskID string
	// Dir is the working directory the agent runs in. Must exist.
	Dir string
	// Prompt is the full text submitted to the agent on start. Ignored when
	// ResumeSessionID is set.
	Prompt string
	// ResumeSessionID reopens an earlier agent session (claude --resume)
	// instead of starting a new one with Prompt.
	ResumeSessionID string
	// Model is passed to claude via --model. Empty means claude's default.
	Model string
	// PermissionMode maps to claude --permission-mode (e.g. "auto").
	PermissionMode string
	// ClaudeBin is the agent binary name or path.
	ClaudeBin string
	// RemoteControl enables Claude Code's Remote Control (--remote-control) so
	// the live session is controllable from Claude Web.
	RemoteControl bool
	// SessionName is the display name for the Remote Control session. It is
	// passed as the explicit name of --remote-control so the flag cannot swallow
	// the prompt argument that follows it. Falls back to Name when empty.
	SessionName string
	// ExtraArgs are passed to claude verbatim, before the prompt (e.g.
	// --dangerously-skip-permissions to bypass the workspace trust dialog).
	ExtraArgs []string
	// LogDir is where the piped session log is written.
	LogDir string
	// ExitCodeFile, when set, makes the pane run the agent non-exec and write
	// the agent's exit code to this path when it finishes. Used by the task
	// dispatcher to report completion; leave empty for an interactive PoC run.
	ExitCodeFile string

	// sessionID is the agent session a fresh launch assigns (--session-id).
	sessionID string
}

// Result reports where a launched session lives.
type Result struct {
	Name    string
	LogFile string
	Command []string
	// SessionID is the agent session the run uses: the one Launch assigned to a
	// fresh run, or the one a resume reopens.
	SessionID string
}

// Launch spawns the tmux session, starts the agent, and begins log capture.
// It fails loudly if tmux or the agent binary are missing, or if the working
// directory does not exist.
func Launch(s Spec) (_ *Result, err error) {
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		return nil, fmt.Errorf("tmux not found on PATH: %w", err)
	}
	if _, err := exec.LookPath(s.ClaudeBin); err != nil {
		return nil, fmt.Errorf("agent binary %q not found on PATH: %w", s.ClaudeBin, err)
	}

	if s.submitsPrompt() && len(s.Prompt) > MaxPromptBytes {
		return nil, fmt.Errorf("prompt is %d bytes; the agent takes at most %d bytes as one argument", len(s.Prompt), MaxPromptBytes)
	}

	info, err := os.Stat(s.Dir)
	if err != nil {
		return nil, fmt.Errorf("working directory %q: %w", s.Dir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("working directory %q is not a directory", s.Dir)
	}

	if err := os.MkdirAll(s.LogDir, 0o700); err != nil {
		return nil, fmt.Errorf("create log dir %q: %w", s.LogDir, err)
	}
	logFile := filepath.Join(s.LogDir, "task-"+s.TaskID+".log")

	// Refuse to reuse a live session name; it would silently attach to the
	// wrong run.
	if hasSession(tmuxBin, s.Name) {
		return nil, fmt.Errorf("tmux session %q already exists", s.Name)
	}

	// a fresh run gets its session id up front, so the task is resumable
	// however it ends; a resume keeps the session it reopens
	sessionID := s.ResumeSessionID
	if s.submitsPrompt() {
		if sessionID, err = newSessionID(); err != nil {
			return nil, fmt.Errorf("assign agent session id: %w", err)
		}
		s.sessionID = sessionID
		if err := resume.Record(logFile, sessionID); err != nil {
			return nil, fmt.Errorf("record agent session: %w", err)
		}
	}

	// The prompt travels through a private file, not the typed command line:
	// tmux refuses send-keys input over ~16 KB. The pane shell deletes the file
	// as it reads it; every error path below deletes it here instead. Staged
	// only after the clash check, so a live session's unread file is kept.
	if s.submitsPrompt() {
		promptFile := PromptFile(s.LogDir, s.TaskID)
		if err := writePrivate(promptFile, s.Prompt); err != nil {
			return nil, fmt.Errorf("write prompt file: %w", err)
		}
		defer func() {
			if err != nil {
				_ = os.Remove(promptFile)
			}
		}()
	}

	// Start an idle shell first so log capture can be armed before the agent
	// produces any output. new-session with an inline command races pipe-pane
	// and drops the first lines. -e sets session env inherited by the pane.
	newArgs := []string{
		"new-session", "-d",
		"-s", s.Name,
		"-c", s.Dir,
		"-e", "FOREMAN_TASK_ID=" + s.TaskID,
	}
	if out, err := exec.Command(tmuxBin, newArgs...).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("tmux new-session failed: %w: %s", err, strings.TrimSpace(string(out)))
	}

	// pipe-pane runs its command through /bin/sh, so quote the log path.
	pipeCmd := fmt.Sprintf("cat >> %s", shellQuote(logFile))
	if out, err := exec.Command(tmuxBin, "pipe-pane", "-t", s.Name, "-o", pipeCmd).CombinedOutput(); err != nil {
		_ = exec.Command(tmuxBin, "kill-session", "-t", s.Name).Run()
		return nil, fmt.Errorf("tmux pipe-pane failed: %w: %s", err, strings.TrimSpace(string(out)))
	}

	// Now hand the agent command to the pane's shell. exec replaces the shell
	// so the process tree ends at the agent, and the shell's line editor holds
	// the keystrokes even if it is not fully ready yet.
	agentArgs := s.agentCommand()
	if out, err := exec.Command(tmuxBin, "send-keys", "-t", s.Name, "-l", s.commandLine()).CombinedOutput(); err != nil {
		_ = exec.Command(tmuxBin, "kill-session", "-t", s.Name).Run()
		return nil, fmt.Errorf("tmux send-keys failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.Command(tmuxBin, "send-keys", "-t", s.Name, "Enter").CombinedOutput(); err != nil {
		_ = exec.Command(tmuxBin, "kill-session", "-t", s.Name).Run()
		return nil, fmt.Errorf("tmux send-keys Enter failed: %w: %s", err, strings.TrimSpace(string(out)))
	}

	// In interactive mode a session that vanished immediately means the agent
	// failed to start. In task mode (ExitCodeFile set) the agent may legitimately
	// finish before this check, so completion is detected via WaitExit instead.
	if s.ExitCodeFile == "" && !hasSession(tmuxBin, s.Name) {
		return nil, fmt.Errorf("session %q exited immediately; check that the agent is authenticated", s.Name)
	}

	return &Result{Name: s.Name, LogFile: logFile, Command: agentArgs, SessionID: sessionID}, nil
}

// agentCommand builds the argv for the coding agent. It starts an interactive
// session (no -p) so the run stays alive, enabling Remote Control via the
// native --remote-control flag, and passes the task prompt as the prompt
// argument so Claude acts on it as the first turn. The prompt is always the
// last argument, behind "--". A resume reopens the given session instead and
// submits nothing.
func (s Spec) agentCommand() []string {
	args := []string{s.ClaudeBin}
	if s.PermissionMode != "" {
		args = append(args, "--permission-mode", s.PermissionMode)
	}
	if s.Model != "" {
		args = append(args, "--model", s.Model)
	}
	if s.RemoteControl {
		// --remote-control takes an optional [name]; always pass an explicit
		// name so it cannot consume the prompt argument that follows it.
		args = append(args, "--remote-control", s.remoteControlName())
	}
	args = append(args, s.ExtraArgs...)
	if s.ResumeSessionID != "" {
		return append(args, "--resume", s.ResumeSessionID)
	}
	if s.sessionID != "" {
		args = append(args, "--session-id", s.sessionID)
	}
	// -- ends option parsing, so a prompt starting with "-" stays the prompt

	return append(args, "--", s.Prompt)
}

// newSessionID returns a random version 4 UUID, the form claude --session-id
// requires.
func newSessionID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80

	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// submitsPrompt reports whether the agent starts with Prompt as its first turn;
// a resume submits nothing.
func (s Spec) submitsPrompt() bool {
	return s.ResumeSessionID == ""
}

// MaxPromptBytes is the largest prompt the agent can take: the prompt is one
// argv string, and Linux caps a single argument at 128 KiB including its NUL.
const MaxPromptBytes = 128*1024 - 1

// maxSessionNameRunes caps the Remote Control name, which is typed into the
// pane as part of the command line: a long title must not break the launch.
const maxSessionNameRunes = 200

// remoteControlName is SessionName capped to maxSessionNameRunes, or Name when
// SessionName is empty.
func (s Spec) remoteControlName() string {
	name := s.SessionName
	if name == "" {
		return s.Name
	}
	if runes := []rune(name); len(runes) > maxSessionNameRunes {
		return string(runes[:maxSessionNameRunes])
	}

	return name
}

// commandLine renders the agent command as the single shell line typed into
// the pane, quoting every field. A submitted prompt is not typed: the line
// reads it from PromptFile into a variable, deletes the file, and passes the
// variable as the trailing prompt argument (see agentCommand). The "." appended
// inside the substitution keeps the prompt's own trailing newlines, which
// command substitution would strip; a file that cannot be read ends the pane
// shell instead of starting the agent with an empty prompt. The construct is
// plain POSIX, so it works in bash, zsh and sh login shells.
// In task mode the line runs non-exec and appends the exit-code capture;
// otherwise it execs the agent so the process tree ends at the agent.
func (s Spec) commandLine() string {
	argv := s.agentCommand()
	words := make([]string, len(argv))
	for i, a := range argv {
		words[i] = shellQuote(a)
	}

	prelude := ""
	if s.submitsPrompt() {
		file := shellQuote(PromptFile(s.LogDir, s.TaskID))
		prelude = fmt.Sprintf(`_fr_p="$(command cat %s && echo .)"; command rm -f %s; [ -n "$_fr_p" ] || exit 1; _fr_p="${_fr_p%%.}"; `, file, file)
		words[len(words)-1] = `"$_fr_p"`
	}
	command := strings.Join(words, " ")

	if s.ExitCodeFile != "" {
		// capture the agent's exit code, record it, then exit the pane shell
		// with the same code so the tmux session actually ends
		return fmt.Sprintf("%s%s; _fr_ec=$?; echo $_fr_ec > %s; exit $_fr_ec", prelude, command, shellQuote(s.ExitCodeFile))
	}

	return prelude + "exec " + command
}

// PromptFile is where Launch stages a task's prompt for the pane shell to read.
func PromptFile(logDir, taskID string) string {
	return filepath.Join(logDir, "task-"+taskID+".prompt")
}

// writePrivate writes content to a fresh file only the runner's user can read.
// A leftover file is replaced rather than reused, so its mode cannot leak in.
func writePrivate(path, content string) error {
	_ = os.Remove(path)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(content); err != nil {
		_ = f.Close()

		return err
	}

	return f.Close()
}

// WaitExit blocks until the named tmux session ends, then reads the exit code
// the pane wrote to exitFile.
func WaitExit(name, exitFile string, poll time.Duration) (int, error) {
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		return -1, err
	}

	for hasSession(tmuxBin, name) {
		time.Sleep(poll)
	}

	data, err := os.ReadFile(exitFile)
	if err != nil {
		return -1, fmt.Errorf("read exit code: %w", err)
	}
	code, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return -1, fmt.Errorf("parse exit code %q: %w", strings.TrimSpace(string(data)), err)
	}
	return code, nil
}

// Cancel gracefully shuts a running session down. It sends the agent two
// Ctrl-C keystrokes (Claude Code exits on a double interrupt) followed by
// /exit, waits up to grace for the session to end on its own, and hard-kills
// the tmux session as a last resort. It is a no-op if the session is already
// gone.
func Cancel(name string, grace time.Duration) error {
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		return err
	}
	if !hasSession(tmuxBin, name) {
		return nil
	}

	_ = exec.Command(tmuxBin, "send-keys", "-t", name, "C-c").Run()
	time.Sleep(300 * time.Millisecond)
	_ = exec.Command(tmuxBin, "send-keys", "-t", name, "C-c").Run()
	time.Sleep(300 * time.Millisecond)
	_ = exec.Command(tmuxBin, "send-keys", "-t", name, "-l", "/exit").Run()
	_ = exec.Command(tmuxBin, "send-keys", "-t", name, "Enter").Run()

	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if !hasSession(tmuxBin, name) {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}

	if !hasSession(tmuxBin, name) {
		return nil
	}
	return exec.Command(tmuxBin, "kill-session", "-t", name).Run()
}

// Alive reports whether a session of that name is currently running.
func Alive(name string) bool {
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		return false
	}

	return hasSession(tmuxBin, name)
}

// Names returns the live tmux sessions whose name starts with prefix. A tmux
// server that is not running yields no names and no error - there is simply
// nothing to adopt. Any other failure is an error: the caller must not take
// it for "no sessions alive".
func Names(prefix string) ([]string, error) {
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		return nil, fmt.Errorf("tmux not found on PATH: %w", err)
	}

	out, err := exec.Command(tmuxBin, "list-sessions", "-F", "#{session_name}").Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && noServer(string(exitErr.Stderr)) {
			return nil, nil
		}

		return nil, fmt.Errorf("list tmux sessions: %w", err)
	}

	var names []string
	for _, line := range strings.Split(string(out), "\n") {
		name := strings.TrimSpace(line)
		if name != "" && strings.HasPrefix(name, prefix) {
			names = append(names, name)
		}
	}

	return names, nil
}

// noServer reports whether tmux failed only because no server is running:
// none was started yet, or the machine rebooted and took its socket along.
func noServer(stderr string) bool {
	return strings.Contains(stderr, "no server running") || strings.Contains(stderr, "No such file or directory")
}

func hasSession(tmuxBin, name string) bool {
	return exec.Command(tmuxBin, "has-session", "-t", name).Run() == nil
}

// shellQuote wraps s in single quotes, escaping any embedded single quotes.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
