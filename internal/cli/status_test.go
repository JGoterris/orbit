package cli

import (
	"testing"

	"github.com/JGoterris/orbit/internal/core/supervisor"
)

func TestStatusTellsOneshotTasksApart(t *testing.T) {
	cases := []struct {
		st           supervisor.ServiceState
		text, detail string
	}{
		{supervisor.ServiceState{Status: supervisor.Exited, Oneshot: true, StartedAt: 1000, StoppedAt: 5200}, "✓ done", "took 4.2s"},
		{supervisor.ServiceState{Status: supervisor.Exited, Oneshot: true, StartedAt: 1000, StoppedAt: 91000}, "✓ done", "took 1m30s"},
		{supervisor.ServiceState{Status: supervisor.Starting, Oneshot: true}, "◐ running", "task"},
		{supervisor.ServiceState{Status: supervisor.Crashed, Oneshot: true, Error: "exited with code 2"}, "✖ crashed", "exited with code 2"},
		{supervisor.ServiceState{Status: supervisor.Exited}, "○ exited", ""},
		{supervisor.ServiceState{Status: supervisor.Starting}, "◐ starting", ""},
		{supervisor.ServiceState{Status: supervisor.Healthy, Health: "http 200"}, "● healthy", "http 200"},
	}
	for _, c := range cases {
		text, _ := statusText(c.st)
		if text != c.text || statusDetail(c.st) != c.detail {
			t.Errorf("%s (oneshot %v) = %q / %q, want %q / %q", c.st.Status, c.st.Oneshot, text, statusDetail(c.st), c.text, c.detail)
		}
	}
	// a finished task reads as a success, an exited service does not
	if _, paint := statusText(supervisor.ServiceState{Status: supervisor.Exited, Oneshot: true}); paint == nil {
		t.Error("a finished oneshot must be coloured")
	}
}
