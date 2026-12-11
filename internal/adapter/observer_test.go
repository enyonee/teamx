package adapter_test

import (
	"slices"
	"testing"

	"github.com/enyonee/teamx/internal/adapter"
	"github.com/enyonee/teamx/internal/api"
)

// Observer names exactly the hooks whose answer the agent never sees: Render shows nothing
// for them, and something for every other hook.
func TestObserverMatchesRender(t *testing.T) {
	want := map[string][]string{
		"claude": {"SessionStart", "UserPromptSubmit", "PostToolUse", "PreToolUse"},
		"codex":  {"SessionStart", "UserPromptSubmit", "PostToolUse", "PreToolUse"},
		"hermes": {"pre_llm_call"},
	}
	resp := api.EventResponse{Context: "c", Notice: "n"}
	for name, shown := range want {
		a, err := adapter.Get(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, native := range a.NativeEvents() {
			isShown := slices.Contains(shown, native)
			if a.Observer(native) == isShown {
				t.Errorf("%s %s: Observer=%v, want %v", name, native, a.Observer(native), !isShown)
			}
			if rendered := len(a.Render(native, resp)) > 0; rendered != isShown {
				t.Errorf("%s %s: Render shows=%v, want %v", name, native, rendered, isShown)
			}
		}
		for _, native := range shown {
			if !slices.Contains(a.NativeEvents(), native) {
				t.Errorf("%s: %s is not a native event", name, native)
			}
		}
	}
	if a, _ := adapter.Get("hermes"); !a.Observer("post_tool_call") {
		t.Error("hermes post_tool_call must be an observer")
	}
}
