package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestPruneStalePlanQuotasKeepsEnabledAndHistory(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	seed := map[string]string{
		"quota.plan.trae-cn.enabled": "false",
		"quota.plan.codex.enabled":   "true",
		"quota.plan.codex.history":   "{}",
		"quota.plan.codex":           `{"provider":"codex","source":"api"}`,
		"quota.plan.stale":           `{"provider":"stale","source":"local"}`,
	}
	for key, value := range seed {
		if err = st.SetSetting(ctx, key, value); err != nil {
			st.Close()
			t.Fatalf("SetSetting(%q): %v", key, err)
		}
	}
	if err = st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	for key, want := range seed {
		got, err := reopened.Setting(ctx, key)
		if err != nil {
			t.Fatalf("Setting(%q): %v", key, err)
		}
		if key == "quota.plan.stale" {
			if got != "" {
				t.Errorf("Setting(%q) = %q, want deleted", key, got)
			}
			continue
		}
		if got != want {
			t.Errorf("Setting(%q) = %q, want %q", key, got, want)
		}
	}
}
