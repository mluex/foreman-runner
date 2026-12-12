// Package resume keeps track of the agent sessions a task ran in, so an ended
// task can be reopened in the same conversation. The runner assigns a fresh
// run its session id and records it next to the task's log; Claude Code also
// prints "Resume this session with: claude --resume <id>" when it exits, which
// names the newest session when a resume moved to a new one.
package resume

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

// tailBytes is how much of the end of a log is searched for the exit hint. The
// hint is the last thing the agent prints, so a short tail keeps ids the
// conversation itself happened to print from being mistaken for it.
const tailBytes = 4096

var (
	sessionID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	exitHint  = regexp.MustCompile(`Resume this session with:\s*claude --resume ([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})`)
	// CSI sequences, OSC sequences, then any other two-byte escape
	escapes = regexp.MustCompile("\x1b(?:\\[[0-?]*[ -/]*[@-~]|\\][^\x07\x1b]*(?:\x07|\x1b\\\\)|.)")
)

// SessionID returns the session id from the exit hint at the end of a log, or
// "" when the log does not end with one (an agent killed hard, or one that
// prints no hint).
func SessionID(logFile string) string {
	f, err := os.Open(logFile)
	if err != nil {
		return ""
	}
	defer f.Close()

	if info, statErr := f.Stat(); statErr == nil && info.Size() > tailBytes {
		if _, seekErr := f.Seek(-tailBytes, io.SeekEnd); seekErr != nil {
			return ""
		}
	}
	tail, err := io.ReadAll(f)
	if err != nil {
		return ""
	}

	matches := exitHint.FindAllSubmatch(escapes.ReplaceAll(tail, nil), -1)
	if len(matches) == 0 {
		return ""
	}

	return strings.ToLower(string(matches[len(matches)-1][1]))
}

// Valid reports whether id has the shape of an agent session id.
func Valid(id string) bool {
	return sessionID.MatchString(id)
}

// Record notes id as a session the task with this log ran in. It is kept next
// to the log, outside the agent's output, so it survives an agent that dies
// before it prints anything.
func Record(logFile, id string) error {
	if !Valid(id) {
		return fmt.Errorf("invalid session id %q", id)
	}
	f, err := os.OpenFile(recordFile(logFile), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(id + "\n"); err != nil {
		_ = f.Close()

		return err
	}

	return f.Close()
}

// Recorded reports whether the task with this log ran in session id: the
// runner recorded it at launch, or the agent named it in the log. A resume is
// only started for a session the task itself ran in, so the server cannot
// point a task at some other conversation on this machine.
func Recorded(logFile, id string) bool {
	if !Valid(id) {
		return false
	}
	if record, err := os.ReadFile(recordFile(logFile)); err == nil {
		for _, line := range strings.Split(string(record), "\n") {
			if line == id {
				return true
			}
		}
	}
	data, err := os.ReadFile(logFile)
	if err != nil {
		return false
	}

	return bytes.Contains(data, []byte("claude --resume "+id))
}

// LastRecorded returns the session Record noted last for the task with this
// log, or "" when none was recorded.
func LastRecorded(logFile string) string {
	record, err := os.ReadFile(recordFile(logFile))
	if err != nil {
		return ""
	}
	lines := strings.Fields(string(record))
	for i := len(lines) - 1; i >= 0; i-- {
		if Valid(lines[i]) {
			return lines[i]
		}
	}

	return ""
}

// recordFile is where Record keeps the sessions of the task with this log.
func recordFile(logFile string) string {
	return strings.TrimSuffix(logFile, ".log") + ".sessions"
}
