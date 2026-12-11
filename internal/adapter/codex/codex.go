// Package codex is the Codex CLI adapter: hook input/output, rollout transcripts and the
// hooks.json / config.toml wiring.
//
// Native events (Codex hooks, enabled by default since 0.170): SessionStart, UserPromptSubmit,
// Stop, SubagentStop, SessionEnd, PostToolUse for apply_patch (touch: the files named in the
// patch) and PreToolUse for apply_patch (a warning before an edit of a file a teammate's live
// session changed; never a block). The stdin JSON is close to Claude Code's. Context is
// injected through hookSpecificOutput.additionalContext on SessionStart, UserPromptSubmit,
// PreToolUse and PostToolUse.
//
// Codex cannot be woken by a background command, so its SessionStart and UserPromptSubmit
// hooks keep a detached `teamx inbox --follow --notifier` running that shows a teammate's new
// question on the desktop (adapter.DesktopNotifier).
//
// Codex kills SessionEnd hooks after 1 s by default (3 s at most), so session_end is deferred:
// the hook writes it to the local spool and a detached process delivers it.
package codex

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/enyonee/teamx/internal/adapter"
	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/redact"
)

const (
	tailBytes    = 4 << 20
	excerptRunes = 30_000
)

var events = []string{"SessionStart", "UserPromptSubmit", "Stop", "SubagentStop", "SessionEnd", "PostToolUse", "PreToolUse"}

// matchers limit an event's hook to some tools: PostToolUse runs only after apply_patch, Codex's
// file-editing tool (codex-rs/core/src/tools/hook_names.rs; "Edit" and "Write" are aliases).
var matchers = map[string]string{"PostToolUse": "apply_patch", "PreToolUse": "apply_patch"}

// Adapter implements adapter.Adapter for Codex.
type Adapter struct{}

func init() { adapter.Register(Adapter{}) }

// Name implements adapter.Adapter.
func (Adapter) Name() string { return "codex" }

// NativeEvents implements adapter.Adapter.
func (Adapter) NativeEvents() []string { return append([]string(nil), events...) }

// Deferred implements adapter.Deferrer: SessionEnd has a 1–3 s budget.
func (Adapter) Deferred(native string) bool { return native == "SessionEnd" }

// hookInput is the subset of Codex's hook JSON that teamx reads (nullable fields decode to "").
type hookInput struct {
	SessionID            string `json:"session_id"`
	TranscriptPath       string `json:"transcript_path"`
	Cwd                  string `json:"cwd"`
	Source               string `json:"source"`
	Prompt               string `json:"prompt"`
	AgentID              string `json:"agent_id"`
	AgentType            string `json:"agent_type"`
	LastAssistantMessage string `json:"last_assistant_message"`
	Reason               string `json:"reason"`
	ToolName             string `json:"tool_name"`
	ToolInput            struct {
		Command string `json:"command"`
	} `json:"tool_input"`
}

// Parse implements adapter.Adapter.
func (Adapter) Parse(native string, input []byte) (*api.Event, error) {
	var in hookInput
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, fmt.Errorf("hook input: %w", err)
	}
	ev := &api.Event{SessionID: in.SessionID, Cwd: in.Cwd}
	switch native {
	case "SessionStart":
		ev.Type, ev.Source = api.SessionStart, in.Source
	case "UserPromptSubmit":
		// agent_id is set only inside a subagent thread; its prompts come from the parent agent
		// and its result arrives with SubagentStop.
		if in.AgentID != "" {
			return nil, nil
		}
		ev.Type, ev.Text = api.Prompt, in.Prompt
	case "Stop":
		ev.Type, ev.Text = api.TurnEnd, in.LastAssistantMessage
		ev.Transcript = TranscriptExcerpt(transcriptPath(in))
	case "SubagentStop":
		agentType := strings.TrimSpace(in.AgentType)
		if agentType == "" {
			agentType = "subagent"
		}
		ev.Type, ev.AgentType, ev.AgentID, ev.Text = api.SubagentDone, agentType, in.AgentID, in.LastAssistantMessage
	case "SessionEnd":
		ev.Type, ev.Reason = api.SessionEnd, in.Reason
		ev.Transcript = TranscriptExcerpt(transcriptPath(in))
	case "PostToolUse":
		paths := PatchPaths(in.ToolInput.Command)
		if len(paths) == 0 {
			return nil, nil
		}
		ev.Type, ev.Paths = api.Touch, paths
	case "PreToolUse":
		return nil, nil // handled by PreEdit
	default:
		return nil, fmt.Errorf("unknown Codex event %q", native)
	}
	return ev, nil
}

// Observer: only the hooks Render answers can show the server's answer.
func (Adapter) Observer(native string) bool {
	return native != "SessionStart" && native != "UserPromptSubmit" && native != "PostToolUse" && native != "PreToolUse"
}

// PreEdit implements adapter.PreEditor: PreToolUse of apply_patch.
func (Adapter) PreEdit(native string, input []byte) (session, cwd string, paths []string, ok bool) {
	if native != "PreToolUse" {
		return "", "", nil, false
	}
	var in hookInput
	if json.Unmarshal(input, &in) != nil || in.ToolName != "" && in.ToolName != "apply_patch" {
		return "", "", nil, true
	}
	return in.SessionID, in.Cwd, PatchPaths(in.ToolInput.Command), true
}

// RenderPreEdit implements adapter.PreEditor: additionalContext only, no permission decision.
func (Adapter) RenderPreEdit(native, warning string) []byte {
	return Adapter{}.Render(native, api.EventResponse{Context: warning})
}

// DesktopNotify implements adapter.DesktopNotifier.
func (Adapter) DesktopNotify(native string) bool {
	return native == "SessionStart" || native == "UserPromptSubmit"
}

// Render implements adapter.Adapter.
func (Adapter) Render(native string, resp api.EventResponse) []byte {
	if (resp.Context == "" && resp.Notice == "") || (native != "SessionStart" && native != "UserPromptSubmit" && native != "PostToolUse" && native != "PreToolUse") {
		return nil
	}
	out := map[string]any{}
	if resp.Context != "" {
		out["hookSpecificOutput"] = map[string]string{"hookEventName": native, "additionalContext": resp.Context}
	}
	if resp.Notice != "" {
		// systemMessage is shown to the person, not to the model
		out["systemMessage"] = resp.Notice
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(out)
	return buf.Bytes()
}

// codexHome is CODEX_HOME, else ~/.codex.
func codexHome() string {
	if d := os.Getenv("CODEX_HOME"); d != "" {
		// Codex canonicalizes CODEX_HOME (symlinks resolved, Windows \\?\ prefix dropped), and
		// the hooks.json path in its trust keys is built from that form
		if r, err := filepath.EvalSymlinks(d); err == nil {
			d = r
		}
		if a, err := filepath.Abs(d); err == nil {
			return a
		}
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".codex")
}

// transcriptPath is the hook's transcript_path; when Codex sends null, the rollout file is
// looked up by the thread id in its name (sessions/YYYY/MM/DD/rollout-<ts>-<id>.jsonl).
func transcriptPath(in hookInput) string {
	if in.TranscriptPath != "" {
		return in.TranscriptPath
	}
	id := in.SessionID
	if id == "" || strings.ContainsAny(id, `/\*?[]`) {
		return ""
	}
	m, _ := filepath.Glob(filepath.Join(codexHome(), "sessions", "*", "*", "*", "rollout-*-"+id+".jsonl"))
	if len(m) == 0 {
		return ""
	}
	return m[len(m)-1]
}

// TranscriptExcerpt returns the user prompts and assistant text from the tail of a Codex rollout
// file (no tool calls, reasoning, developer or injected instruction messages), scrubbed of
// credentials and cut to the last excerptRunes runes.
func TranscriptExcerpt(path string) string {
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > tailBytes {
		if _, err := f.Seek(st.Size()-tailBytes, io.SeekStart); err != nil {
			return ""
		}
	}
	var out []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), tailBytes)
	for sc.Scan() {
		var rec struct {
			Type    string `json:"type"`
			Payload struct {
				Type    string `json:"type"`
				Role    string `json:"role"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"payload"`
		}
		if json.Unmarshal(sc.Bytes(), &rec) != nil || rec.Type != "response_item" || rec.Payload.Type != "message" {
			continue
		}
		var texts []string
		for _, c := range rec.Payload.Content {
			t := strings.TrimSpace(c.Text)
			switch {
			case t == "":
			case rec.Payload.Role == "user" && c.Type == "input_text" && !injected(t):
				texts = append(texts, t)
			case rec.Payload.Role == "assistant" && c.Type == "output_text":
				texts = append(texts, t)
			}
		}
		if len(texts) == 0 {
			continue
		}
		label := "USER: "
		if rec.Payload.Role == "assistant" {
			label = "ASSISTANT: "
		}
		out = append(out, label+strings.Join(texts, "\n"))
	}
	s := []rune(redact.String(strings.Join(out, "\n")))
	if len(s) > excerptRunes {
		s = s[len(s)-excerptRunes:]
	}
	return string(s)
}

// injected reports user-role text that Codex adds itself (AGENTS.md, environment context, ...).
func injected(t string) bool {
	return strings.HasPrefix(t, "<") || strings.HasPrefix(t, "# AGENTS.md instructions")
}

// patchHeaders are the apply_patch lines that name a file (relative to the tool's cwd or absolute).
var patchHeaders = []string{"*** Add File: ", "*** Update File: ", "*** Delete File: ", "*** Move to: "}

// PatchPaths lists the files an apply_patch envelope changes, in order, without duplicates.
func PatchPaths(patch string) []string {
	var out []string
	for _, line := range strings.Split(patch, "\n") {
		line = strings.TrimRight(line, "\r")
		for _, h := range patchHeaders {
			if p, ok := strings.CutPrefix(line, h); ok {
				if p = strings.TrimSpace(p); p != "" && !slices.Contains(out, p) {
					out = append(out, p)
				}
			}
		}
	}
	return out
}
