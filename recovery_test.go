package main

import (
	"reflect"
	"testing"

	"github.com/mluex/foreman-runner/internal/taskstate"
)

func TestClassifyRecovery(t *testing.T) {
	stored := func(taskID string) taskstate.State {
		return taskstate.State{TaskID: taskID, Session: sessionPrefix + taskID, SessionID: "2a3310d3-a725-4ef3-bbf4-b9ff5616bf3d"}
	}

	cases := []struct {
		name   string
		states []taskstate.State
		live   []string
		exited map[string]bool
		want   recovery
	}{
		{
			name:   "a task whose session is still alive is adopted",
			states: []taskstate.State{stored("a")},
			live:   []string{sessionPrefix + "a"},
			want:   recovery{Adopt: []taskstate.State{stored("a")}},
		},
		{
			name:   "a live session wins over an exit file left from an earlier run",
			states: []taskstate.State{stored("a")},
			live:   []string{sessionPrefix + "a"},
			exited: map[string]bool{"a": true},
			want:   recovery{Adopt: []taskstate.State{stored("a")}},
		},
		{
			name:   "a task whose session ended while the runner was down is closed out from its exit file",
			states: []taskstate.State{stored("a")},
			exited: map[string]bool{"a": true},
			want:   recovery{Ended: []taskstate.State{stored("a")}},
		},
		{
			name:   "a task with neither a session nor an exit file was interrupted",
			states: []taskstate.State{stored("a")},
			want:   recovery{Interrupted: []taskstate.State{stored("a")}},
		},
		{
			name: "a live session the runner has no state for is adopted with what its name tells",
			live: []string{sessionPrefix + "b"},
			want: recovery{Adopt: []taskstate.State{{TaskID: "b", Session: sessionPrefix + "b"}}},
		},
		{
			name:   "a state written without a session name is matched by the task's default session",
			states: []taskstate.State{{TaskID: "a"}},
			live:   []string{sessionPrefix + "a"},
			want:   recovery{Adopt: []taskstate.State{{TaskID: "a", Session: sessionPrefix + "a"}}},
		},
		{
			name:   "every task lands in exactly one group, in task order",
			states: []taskstate.State{stored("c"), stored("a"), stored("b")},
			live:   []string{sessionPrefix + "a", sessionPrefix + "d"},
			exited: map[string]bool{"b": true},
			want: recovery{
				Adopt:       []taskstate.State{stored("a"), {TaskID: "d", Session: sessionPrefix + "d"}},
				Ended:       []taskstate.State{stored("b")},
				Interrupted: []taskstate.State{stored("c")},
			},
		},
		{
			name: "nothing stored and nothing alive leaves nothing to do",
			want: recovery{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyRecovery(tc.states, tc.live, tc.exited)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("classifyRecovery()\n got %+v\nwant %+v", got, tc.want)
			}
		})
	}
}
