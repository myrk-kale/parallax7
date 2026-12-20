package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestResolveActivationsAndOverrides(t *testing.T) {
	t.Setenv("PARALLAX7_PRESETS_DIR", t.TempDir())

	acts, _, err := resolveActivations("safe", []string{"prune:keep_recent=6"}, []string{"compact.max_tokens=180000"})
	if err != nil {
		t.Fatalf("resolveActivations: %v", err)
	}
	if len(acts) != 3 {
		t.Fatalf("expected 3 activations, got %d: %+v", len(acts), acts)
	}
	if acts[1].Name != "compact" || acts[1].Params["max_tokens"] != 180000 {
		t.Fatalf("expected compact max_tokens override, got %+v", acts[1])
	}
	if acts[2].Name != "prune" || acts[2].Params["keep_recent"] != 6 {
		t.Fatalf("expected prune keep_recent=6, got %+v", acts[2])
	}

	// Targeting a non-enabled extension must fail clearly.
	if _, _, err := resolveActivations("", []string{"secrets"}, []string{"mock.status=429"}); err == nil {
		t.Fatal("expected error for --ext-param targeting disabled extension")
	}
}

func TestExtensionsAndPresetSubcommands(t *testing.T) {
	t.Setenv("PARALLAX7_PRESETS_DIR", t.TempDir())

	var out bytes.Buffer
	if err := extensionsCmd(nil, &out); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"compact", "experiment", "mock", "prune", "secrets"} {
		if !strings.Contains(out.String(), name) {
			t.Fatalf("extensions output missing %q:\n%s", name, out.String())
		}
	}

	out.Reset()
	if err := presetCmd([]string{"create", "ci-mock", "--description", "CI deterministic mock", "--ext", "mock:status=200", "--ext-param", "mock.text=CI OK"}, nil, &out); err != nil {
		t.Fatalf("preset create: %v", err)
	}
	if !strings.Contains(out.String(), `saved preset "ci-mock"`) {
		t.Fatalf("unexpected create output: %s", out.String())
	}

	out.Reset()
	if err := presetCmd([]string{"show", "ci-mock"}, nil, &out); err != nil {
		t.Fatalf("preset show: %v", err)
	}
	if !strings.Contains(out.String(), `"CI OK"`) {
		t.Fatalf("preset show output missing text:\n%s", out.String())
	}

	out.Reset()
	if err := presetCmd([]string{"list"}, nil, &out); err != nil {
		t.Fatalf("preset list: %v", err)
	}
	if !strings.Contains(out.String(), "ci-mock") || !strings.Contains(out.String(), "safe") {
		t.Fatalf("preset list missing entries:\n%s", out.String())
	}

	out.Reset()
	if err := presetCmd([]string{"delete", "ci-mock"}, nil, &out); err != nil {
		t.Fatalf("preset delete: %v", err)
	}
}
