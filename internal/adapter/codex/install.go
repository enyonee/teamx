package codex

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/enyonee/teamx/internal/adapter"
	"github.com/enyonee/teamx/internal/cmdline"
	"github.com/enyonee/teamx/internal/jsonfile"
)

// Wiring (user scope only):
//
//	$CODEX_HOME/hooks.json   one teamx group per event, appended at the END of each event's
//	                         array so the indexes of other groups (part of their trust keys)
//	                         never move;
//	$CODEX_HOME/config.toml  a marked block with [mcp_servers.team] and one
//	                         [hooks.state."<hooks.json>:<event>:<group>:<handler>"] trusted_hash
//	                         per teamx hook. Codex runs a user-level hook only when this hash
//	                         matches; without it the hooks are silently skipped.
//
// Uninstall removes our groups: a trailing group is dropped, a group followed by other groups is
// replaced with an empty placeholder {"hooks":[]} so the later groups keep their indexes.
const (
	mcpName    = "team"
	hookMark   = " hook --agent codex "
	blockStart = "# >>> teamx: managed by `teamx install --agent codex`; remove with `teamx uninstall --agent codex` >>>"
	blockEnd   = "# <<< teamx <<<"
)

// hookTimeouts are the seconds written per event; SessionEnd is capped at 3 s by Codex.
var hookTimeouts = map[string]int{"SessionStart": 10, "UserPromptSubmit": 10, "Stop": 10, "SubagentStop": 10, "SessionEnd": 2,
	"PostToolUse": 10, "PreToolUse": 10}

// eventLabels are Codex's snake_case event names used in trust keys and hashes.
var eventLabels = map[string]string{"SessionStart": "session_start", "UserPromptSubmit": "user_prompt_submit",
	"Stop": "stop", "SubagentStop": "subagent_stop", "SessionEnd": "session_end", "PostToolUse": "post_tool_use", "PreToolUse": "pre_tool_use"}

// matcherEvents accept a matcher; for the others Codex ignores it (also in the trust hash).
var matcherEvents = map[string]bool{"PreToolUse": true, "PermissionRequest": true, "PostToolUse": true,
	"SessionStart": true, "SessionEnd": true, "SubagentStart": true, "SubagentStop": true,
	"PreCompact": true, "PostCompact": true}

// HookCommand is the command line written for a native event (see package cmdline for how
// the binary path is rendered on each system).
func HookCommand(binary, event string) (string, error) {
	exe, err := cmdline.Executable(binary)
	if err != nil {
		return "", err
	}
	return exe + hookMark + event, nil
}

// hookCommand is HookCommand for a binary path Install has already checked.
func hookCommand(binary, event string) string {
	c, _ := HookCommand(binary, event)
	return c
}

// TrustHash reproduces Codex's trusted_hash of one command hook: SHA-256 over the compact JSON,
// keys sorted, of {"event_name": <snake_case event>, "matcher": <only when set and the event
// takes one>, "hooks": [{"type":"command","command":…,"timeout":<seconds, default 600; for
// SessionEnd default 1, clamped to 1..3>,"async":…, "statusMessage"/"additionalContextLimit"
// only when set}]}.
func TrustHash(event, matcher string, handler map[string]any) string {
	label := eventLabels[event]
	if label == "" {
		label = snake(event)
	}
	h := map[string]any{"type": "command", "command": handler["command"], "async": false}
	if v, ok := handler["async"].(bool); ok {
		h["async"] = v
	}
	timeout := int64(600)
	if n, ok := number(handler["timeout"]); ok {
		timeout = max(n, 1)
	} else if event == "SessionEnd" || event == "Interrupt" {
		timeout = 1
	}
	if event == "SessionEnd" || event == "Interrupt" {
		timeout = min(max(timeout, 1), 3)
	}
	h["timeout"] = timeout
	if v, ok := handler["statusMessage"].(string); ok {
		h["statusMessage"] = v
	}
	if v, ok := number(handler["additionalContextLimit"]); ok {
		h["additionalContextLimit"] = v
	}
	id := map[string]any{"event_name": label, "hooks": []any{h}}
	if matcher != "" && matcherEvents[event] {
		id["matcher"] = matcher
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(id) // maps marshal with sorted keys
	sum := sha256.Sum256(bytes.TrimRight(buf.Bytes(), "\n"))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func number(v any) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case float64:
		return int64(n), true
	case int:
		return int64(n), true
	case int64:
		return n, true
	}
	return 0, false
}

func snake(s string) string {
	var b strings.Builder
	for i, r := range s {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				b.WriteByte('_')
			}
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}

// stateKey is Codex's config key of one hook handler.
func stateKey(hooksPath, event string, group, handler int) string {
	return fmt.Sprintf("%s:%s:%d:%d", hooksPath, eventLabels[event], group, handler)
}

func paths(o adapter.InstallOptions) (hooksPath, configPath string, err error) {
	if o.Scope != "" && o.Scope != "user" {
		return "", "", fmt.Errorf("the codex adapter installs into the user's CODEX_HOME only (scope %q is not supported)", o.Scope)
	}
	home := codexHome()
	return filepath.Join(home, "hooks.json"), filepath.Join(home, "config.toml"), nil
}

func isOurHandler(h any) bool {
	m, ok := h.(map[string]any)
	if !ok {
		return false
	}
	cmd, _ := m["command"].(string)
	return strings.Contains(cmd, hookMark)
}

// stripGroups removes teamx handlers from every event of a hooks.json object and returns the
// trust keys they had. A group made only of teamx handlers becomes an empty placeholder when
// other groups follow it, and is dropped when nothing follows.
func stripGroups(hooksPath string, data map[string]any) []string {
	hooks, ok := data["hooks"].(map[string]any)
	if !ok {
		return nil
	}
	var keys []string
	for event, v := range hooks {
		groups, ok := v.([]any)
		if !ok {
			continue
		}
		touched := make([]bool, len(groups))
		for gi, g := range groups {
			gm, ok := g.(map[string]any)
			inner, ok2 := gm["hooks"].([]any)
			if !ok || !ok2 {
				continue
			}
			var keep []any
			for hi, h := range inner {
				if isOurHandler(h) {
					if eventLabels[event] != "" {
						keys = append(keys, stateKey(hooksPath, event, gi, hi))
					}
					touched[gi] = true
					continue
				}
				keep = append(keep, h)
			}
			if touched[gi] {
				ng := map[string]any{}
				for k, val := range gm {
					ng[k] = val
				}
				if keep == nil {
					keep = []any{}
				}
				ng["hooks"] = keep
				groups[gi] = ng
			}
		}
		// drop emptied teamx groups from the end; earlier ones stay as placeholders
		for len(groups) > 0 {
			last := len(groups) - 1
			gm, _ := groups[last].(map[string]any)
			inner, _ := gm["hooks"].([]any)
			if !touched[last] || len(inner) > 0 {
				break
			}
			groups, touched = groups[:last], touched[:last]
		}
		if len(groups) == 0 {
			delete(hooks, event)
		} else {
			hooks[event] = groups
		}
	}
	if len(hooks) == 0 {
		delete(data, "hooks")
	}
	return keys
}

// tomlKey renders a TOML basic string.
func tomlKey(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func stateHeader(key string) string { return "[hooks.state." + tomlKey(key) + "]" }

// removeBlock drops our marked block from config.toml text. A start marker without its end
// marker (edited by hand) is an error: where the block ends is unknown, so nothing is cut.
func removeBlock(p, text string) (string, error) {
	i := strings.Index(text, blockStart)
	if i < 0 {
		return text, nil
	}
	j := strings.Index(text[i:], blockEnd)
	if j < 0 {
		return "", fmt.Errorf("%s: the teamx block start marker has no end marker %q after it, so where the "+
			"block ends is unknown; nothing was changed. Restore the end marker or remove the block by hand", p, blockEnd)
	}
	end := i + j + len(blockEnd)
	if end < len(text) && text[end] == '\n' {
		end++
	}
	before := strings.TrimRight(text[:i], "\n")
	if before != "" {
		before += "\n"
	}
	rest := text[end:]
	if before != "" && rest != "" {
		before += "\n"
	}
	return before + rest, nil
}

// removeSections drops the tables whose header line equals one of headers (e.g. trust entries
// Codex wrote itself after the user approved a teamx hook in /hooks). A table runs until the
// next header line.
func removeSections(text string, headers map[string]bool) string {
	if len(headers) == 0 {
		return text
	}
	lines := strings.SplitAfter(text, "\n")
	var out []string
	skip := false
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "[") {
			skip = headers[t]
		}
		if !skip {
			out = append(out, l)
		}
	}
	return strings.Join(out, "")
}

// hasTable reports whether a TOML document defines mcp_servers.<name>.
func mcpEntry(text, name string) (map[string]any, bool) {
	var doc map[string]any
	if _, err := toml.Decode(text, &doc); err != nil {
		return nil, false
	}
	servers, _ := doc["mcp_servers"].(map[string]any)
	m, ok := servers[name].(map[string]any)
	return m, ok
}

func readText(p string) (string, os.FileMode, bool, error) {
	b, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return "", 0o600, false, nil
	}
	if err != nil {
		return "", 0, false, err
	}
	mode := os.FileMode(0o600)
	if st, err := os.Stat(p); err == nil {
		mode = st.Mode().Perm()
	}
	return string(b), mode, true, nil
}

// writeText backs up the old file and replaces it atomically, keeping its mode.
func writeText(p, old, text string, mode os.FileMode, existed bool, changes *[]string) error {
	if existed && old == text {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	var prev []byte
	if existed {
		prev = []byte(old)
	}
	return jsonfile.Replace(p, prev, []byte(text), mode, changes)
}

func validTOML(p, text string) error {
	var v map[string]any
	if _, err := toml.Decode(text, &v); err != nil {
		return fmt.Errorf("%s would not be valid TOML after the edit (left unchanged): %w", p, err)
	}
	return nil
}

// Install implements adapter.Adapter.
func (Adapter) Install(o adapter.InstallOptions) ([]string, error) {
	if !filepath.IsAbs(o.Binary) {
		return nil, fmt.Errorf("binary path must be absolute: %q", o.Binary)
	}
	if _, err := cmdline.Executable(o.Binary); err != nil {
		return nil, err
	}
	hooksPath, configPath, err := paths(o)
	if err != nil {
		return nil, err
	}
	cfgText, cfgMode, cfgExisted, err := readText(configPath)
	if err != nil {
		return nil, err
	}
	if err := validTOML(configPath, cfgText); err != nil && cfgExisted {
		return nil, fmt.Errorf("%s is not valid TOML; not touching it: %w", configPath, err)
	}
	outside, err := removeBlock(configPath, cfgText)
	if err != nil {
		return nil, err
	}
	if m, ok := mcpEntry(outside, mcpName); ok {
		args, _ := m["args"].([]any)
		if len(args) == 0 || args[0] != "mcp" || !strings.Contains(fmt.Sprint(m["command"]), "teamx") {
			return nil, fmt.Errorf("%s: an unrelated MCP server named %q exists; not overwriting it", configPath, mcpName)
		}
	}

	hf, err := jsonfile.Load(hooksPath)
	if err != nil {
		return nil, err
	}
	stale := map[string]bool{}
	for _, k := range stripGroups(hooksPath, hf.Data) {
		stale[stateHeader(k)] = true
	}
	hooks, _ := hf.Data["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	var state []string
	for _, ev := range events {
		groups, _ := hooks[ev].([]any)
		h := map[string]any{"type": "command", "command": hookCommand(o.Binary, ev), "timeout": hookTimeouts[ev]}
		key := stateKey(hooksPath, ev, len(groups), 0)
		stale[stateHeader(key)] = true
		state = append(state, stateHeader(key)+"\ntrusted_hash = "+strconv.Quote(TrustHash(ev, matchers[ev], h))+"\n")
		group := map[string]any{"hooks": []any{h}}
		if m := matchers[ev]; m != "" {
			group["matcher"] = m
		}
		hooks[ev] = append(groups, group)
	}
	hf.Data["hooks"] = hooks

	var block strings.Builder
	block.WriteString(blockStart + "\n")
	fmt.Fprintf(&block, "[mcp_servers.%s]\ncommand = %s\nargs = [\"mcp\", \"--agent\", \"codex\"]\nstartup_timeout_sec = 30\n",
		mcpName, tomlKey(o.Binary))
	for _, s := range state {
		block.WriteString("\n" + s)
	}
	block.WriteString(blockEnd + "\n")
	base := strings.TrimRight(removeSections(outside, stale), "\n")
	newText := block.String()
	if base != "" {
		newText = base + "\n\n" + newText
	}
	if err := validTOML(configPath, newText); err != nil {
		return nil, err
	}

	var changes []string
	if o.DryRun {
		if hf.Changed() {
			changes = append(changes, "would update "+hooksPath)
		}
		if newText != cfgText {
			changes = append(changes, "would update "+configPath)
		}
		return changes, nil
	}
	if err := hf.Save(false, &changes); err != nil {
		return changes, err
	}
	if err := writeText(configPath, cfgText, newText, cfgMode, cfgExisted, &changes); err != nil {
		return changes, err
	}
	changes = append(changes, "check in Codex: /hooks should list the teamx hooks as trusted")
	return changes, nil
}

// Uninstall implements adapter.Adapter.
func (Adapter) Uninstall(o adapter.InstallOptions) ([]string, error) {
	hooksPath, configPath, err := paths(o)
	if err != nil {
		return nil, err
	}
	var changes []string
	hf, err := jsonfile.Load(hooksPath)
	if err != nil {
		return nil, err
	}
	stale := map[string]bool{}
	if hf.Exists() {
		for _, k := range stripGroups(hooksPath, hf.Data) {
			stale[stateHeader(k)] = true
		}
	}
	cfgText, cfgMode, cfgExisted, err := readText(configPath)
	if err != nil {
		return nil, err
	}
	newText := cfgText
	if cfgExisted {
		outside, err := removeBlock(configPath, cfgText)
		if err != nil {
			return nil, err
		}
		newText = removeSections(outside, stale)
		if err := validTOML(configPath, newText); err != nil {
			return nil, err
		}
	}
	if o.DryRun {
		if hf.Exists() && hf.Changed() {
			changes = append(changes, "would update "+hooksPath)
		}
		if newText != cfgText {
			changes = append(changes, "would update "+configPath)
		}
		return changes, nil
	}
	if hf.Exists() {
		if err := hf.Save(false, &changes); err != nil {
			return changes, err
		}
	}
	if cfgExisted {
		if err := writeText(configPath, cfgText, newText, cfgMode, true, &changes); err != nil {
			return changes, err
		}
	}
	return changes, nil
}
