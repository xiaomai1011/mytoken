package providers

import (
	"strings"
	"testing"

	"github.com/nerv-base/mytoken/internal/quota/plan"
)

func TestAll(t *testing.T) {
	list := All()
	if len(list) < 13 {
		t.Fatalf("providers = %d, want at least 13", len(list))
	}
	registry, err := plan.NewRegistry(list...)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	base := map[string]bool{
		"codex": true, "claude": true, "cursor": true, "copilot": true,
		"antigravity": true, "glm": true, "deepseek": true, "trae-cn": true,
		"trae-global": true, "workbuddy": true, "workbuddy-ai": true,
		"qoder-cn": true, "zcode": true,
	}
	for id := range base {
		if _, ok := registry.Lookup(id); !ok {
			t.Errorf("missing provider %q", id)
		}
	}
	for _, p := range list {
		if base[p.ID()] {
			continue
		}
		if !strings.HasPrefix(p.ID(), "antigravity-") {
			t.Errorf("unexpected extra provider %q", p.ID())
		}
	}
}
