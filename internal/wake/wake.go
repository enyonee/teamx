// Package wake tells the notifications that woke an agent from the messages its operator typed.
// Both reach the server as prompts; each agent marks its own in its own way.
package wake

import (
	"regexp"
	"strings"
)

// hermesWake starts the messages Hermes itself puts in as the user's when a background process
// or delegation reports back (tools/process_registry_notifications.py, gateway/
// run_notifications.py, gateway/session_automation.py). Scheduled runs are not among them.
var hermesWake = regexp.MustCompile(`^\[(?:IMPORTANT: (?:Background process proc_|[0-9]+ background (?:processes completed|process results arrived|subagent delegations completed)|Watch[ -]pattern)|Background process proc_\S+ heartbeat #|ASYNC DELEGATION )`)

// Up reports that text is a notification, recognized only at its start: a message that merely
// quotes one is the operator's.
func Up(agent, text string) bool {
	text = strings.TrimLeft(text, " \t\n")
	return strings.HasPrefix(text, "<task-notification>") || agent == "hermes" && hermesWake.MatchString(text)
}
