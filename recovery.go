package main

import (
	"sort"
	"strings"

	"github.com/mluex/foreman-runner/internal/taskstate"
)

// recovery is what the runner finds on start for the tasks a previous process
// left behind, each task in exactly one group, ordered by task id.
type recovery struct {
	// Adopt are tasks whose session is still alive: the runner only restarted.
	Adopt []taskstate.State
	// Ended are tasks whose session ended while the runner was down and left
	// its exit code behind.
	Ended []taskstate.State
	// Interrupted are tasks whose session is gone without an exit code: the
	// machine rebooted, or tmux was killed, before the agent exited.
	Interrupted []taskstate.State
}

// classifyRecovery sorts the stored task states and the live task sessions
// into what the runner does with each task on start. exited names the tasks
// whose exit file exists. A live session the runner has no state for is
// adopted with what its name tells. It does no I/O, so the decision can be
// tested on its own.
func classifyRecovery(states []taskstate.State, live []string, exited map[string]bool) recovery {
	alive := make(map[string]bool, len(live))
	for _, name := range live {
		alive[name] = true
	}

	tasks := make(map[string]taskstate.State, len(states)+len(live))
	for _, st := range states {
		if st.Session == "" {
			st.Session = sessionPrefix + st.TaskID
		}
		tasks[st.TaskID] = st
	}
	for _, name := range live {
		taskID := strings.TrimPrefix(name, sessionPrefix)
		if _, known := tasks[taskID]; !known {
			tasks[taskID] = taskstate.State{TaskID: taskID, Session: name}
		}
	}

	ids := make([]string, 0, len(tasks))
	for taskID := range tasks {
		ids = append(ids, taskID)
	}
	sort.Strings(ids)

	var r recovery
	for _, taskID := range ids {
		st := tasks[taskID]
		switch {
		case alive[st.Session]:
			r.Adopt = append(r.Adopt, st)
		case exited[taskID]:
			r.Ended = append(r.Ended, st)
		default:
			r.Interrupted = append(r.Interrupted, st)
		}
	}

	return r
}
