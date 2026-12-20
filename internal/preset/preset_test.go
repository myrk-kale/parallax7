package preset_test

import (
	"strings"
	"testing"

	"github.com/myrk-kale/parallax7/internal/builtin"
	"github.com/myrk-kale/parallax7/internal/preset"
)

func TestBuiltInAndUserPresetLifecycle(t *testing.T) {
	t.Setenv("PARALLAX7_PRESETS_DIR", t.TempDir())

	list, err := preset.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) < 4 {
		t.Fatalf("expected built-in presets, got %d", len(list))
	}

	dev, err := preset.Load("dev")
	if err != nil || !dev.BuiltIn || len(dev.Extensions) != 3 {
		t.Fatalf("Load(dev) = %+v, %v", dev, err)
	}

	custom := preset.Preset{
		Name:        "team-strict",
		Description: "Strict secret guard and 150k compact",
		Extensions: []builtin.Activation{
			{Name: "secrets", Params: map[string]any{"action": "block"}},
			{Name: "compact", Params: map[string]any{"max_tokens": 150000}},
		},
	}
	savedPath, err := preset.Save(custom, false, nil)
	if err != nil || !strings.HasSuffix(savedPath, "team-strict.json") {
		t.Fatalf("Save = %q, %v", savedPath, err)
	}
	if _, err := preset.Save(custom, false, nil); err == nil {
		t.Fatal("expected overwrite refusal without force")
	}
	if _, err := preset.Save(custom, true, nil); err != nil {
		t.Fatalf("Save(force) = %v", err)
	}

	loaded, err := preset.Load("team-strict")
	if err != nil || loaded.BuiltIn || len(loaded.Extensions) != 2 {
		t.Fatalf("Load(team-strict) = %+v, %v", loaded, err)
	}

	if err := preset.Delete("dev"); err == nil {
		t.Fatal("expected error deleting built-in preset")
	}
	if err := preset.Delete("team-strict"); err != nil {
		t.Fatalf("Delete(team-strict) = %v", err)
	}
	if _, err := preset.Load("team-strict"); err == nil {
		t.Fatal("deleted preset should not load")
	}
}

func TestPresetValidationAndMerge(t *testing.T) {
	t.Setenv("PARALLAX7_PRESETS_DIR", t.TempDir())

	if _, err := preset.Save(preset.Preset{
		Name:       "../escape",
		Extensions: []builtin.Activation{{Name: "secrets"}},
	}, false, nil); err == nil {
		t.Fatal("expected invalid preset name error")
	}

	if _, err := preset.Save(preset.Preset{
		Name:       "bad-param",
		Extensions: []builtin.Activation{{Name: "compact", Params: map[string]any{"nope": 1}}},
	}, false, nil); err == nil {
		t.Fatal("expected validation error for unknown extension param")
	}

	base := []builtin.Activation{
		{Name: "compact", Params: map[string]any{"max_tokens": 250000, "mode": "error"}},
		{Name: "secrets", Params: map[string]any{"action": "block"}},
	}
	extra := []builtin.Activation{
		{Name: "compact", Params: map[string]any{"max_tokens": 120000}},
		{Name: "prune"},
	}
	merged := preset.MergeActivations(base, extra)
	if len(merged) != 3 {
		t.Fatalf("merged len = %d, want 3", len(merged))
	}
	if merged[0].Params["max_tokens"] != 120000 || merged[0].Params["mode"] != "error" {
		t.Fatalf("compact params not merged properly: %+v", merged[0].Params)
	}
	if merged[2].Name != "prune" {
		t.Fatalf("expected prune appended, got %+v", merged[2])
	}
}
