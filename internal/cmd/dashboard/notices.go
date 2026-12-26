package dashboard

import (
	"os"
	"slices"
	"strings"
	"sync"
)

// dashboardNotices is where dashboard code writes warnings. While the dashboard
// owns the terminal it keeps them for the warning line, because stderr would
// overwrite the screen.
type dashboardNotices struct {
	mu    sync.Mutex
	held  bool
	lines []string
}

func (n *dashboardNotices) hold(held bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.held = held
}

func (n *dashboardNotices) Write(p []byte) (int, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.held {
		return os.Stderr.Write(p)
	}
	for line := range strings.Lines(string(p)) {
		line = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(line), "kwt: "), "warning: ")
		if line != "" && !slices.Contains(n.lines, line) {
			n.lines = append(n.lines, line)
		}
	}
	return len(p), nil
}

// take returns the kept warnings and forgets them.
func (n *dashboardNotices) take() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	lines := n.lines
	n.lines = nil
	return lines
}
