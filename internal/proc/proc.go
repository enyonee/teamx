// Package proc finds the ancestors of this process: the hooks record the agent process they
// run under, and the MCP server started by the same agent finds its session by its parent.
package proc

import "os"

// Ancestors returns up to n process ids above this process, the parent first. It stops at the
// first id it cannot read and never lists pid 0 or 1.
func Ancestors(n int) []int {
	var out []int
	pid := os.Getppid()
	for len(out) < n && pid > 1 {
		out = append(out, pid)
		next, ok := parentOf(pid)
		if !ok || next == pid {
			break
		}
		pid = next
	}
	return out
}
