package desk

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestInitDeskEmbeddedDotAgentsPreserveAndForce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "feishu-desk")

	res, err := InitDesk(InitOptions{
		Dir:     dir,
		BinPath: "/opt/bin/agent-feishu-hub",
	})
	if err != nil {
		t.Fatalf("InitDesk failed: %v", err)
	}

	wantFiles := []string{
		"AGENTS.md",
		"prompts/manager-dispatch.md",
		"prompts/worker-protocol.md",
		".agents/skills/feishu-hub-ops/SKILL.md",
		"state/workers.json",
		"outputs/.gitkeep",
	}
	for _, rel := range wantFiles {
		if !slices.Contains(res.Created, rel) {
			t.Fatalf("expected %q in Created list, got %#v", rel, res.Created)
		}
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("expected generated file %q: %v", rel, err)
		}
	}

	// Verify {{BIN}} placeholder was rendered cleanly.
	skillRaw, err := os.ReadFile(filepath.Join(dir, ".agents/skills/feishu-hub-ops/SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(skillRaw), "/opt/bin/agent-feishu-hub send-user") || strings.Contains(string(skillRaw), "{{BIN}}") {
		t.Fatalf("expected {{BIN}} placeholder rendered in SKILL.md")
	}

	// Customize manager prompt and state/workers.json, then re-run without Force -> must preserve customizations.
	mgrPromptPath := filepath.Join(dir, "prompts/manager-dispatch.md")
	if err := os.WriteFile(mgrPromptPath, []byte("# CUSTOMIZED PROMPT\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	workersPath := filepath.Join(dir, "state/workers.json")
	customWorkers := "{\"version\":1,\"workers\":[{\"worker_id\":\"w-keep\"}]}\n"
	if err := os.WriteFile(workersPath, []byte(customWorkers), 0o644); err != nil {
		t.Fatal(err)
	}

	res2, err := InitDesk(InitOptions{
		Dir:     dir,
		BinPath: "/opt/bin/agent-feishu-hub",
	})
	if err != nil {
		t.Fatalf("second InitDesk failed: %v", err)
	}
	if len(res2.Created) != 0 || len(res2.Updated) != 0 || len(res2.Skipped) != len(wantFiles) {
		t.Fatalf("expected all files skipped on non-force re-run, got %+v", res2)
	}
	gotPrompt, _ := os.ReadFile(mgrPromptPath)
	if string(gotPrompt) != "# CUSTOMIZED PROMPT\n" {
		t.Fatalf("expected customized prompt preserved, got %q", string(gotPrompt))
	}

	// Simulate legacy .agents/rules/ files before Force upgrade.
	legacyDir := filepath.Join(dir, ".agents/rules")
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, legacy := range []string{"manager-dispatch.md", "worker-protocol.md"} {
		if err := os.WriteFile(filepath.Join(legacyDir, legacy), []byte("# OLD\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Re-run with Force=true -> updates prompts/skills, preserves state/workers.json, and removes legacy rules.
	res3, err := InitDesk(InitOptions{
		Dir:     dir,
		BinPath: "/other/agent-feishu-hub",
		Force:   true,
	})
	if err != nil {
		t.Fatalf("force InitDesk failed: %v", err)
	}
	if len(res3.Updated) != len(wantFiles)-1 {
		t.Fatalf("expected %d files updated with Force (excluding state/workers.json), got %+v", len(wantFiles)-1, res3)
	}
	if !slices.Equal(res3.Skipped, []string{"state/workers.json"}) {
		t.Fatalf("expected state/workers.json skipped on Force upgrade, got %+v", res3.Skipped)
	}
	if len(res3.Removed) != 2 || !slices.Contains(res3.Removed, ".agents/rules/manager-dispatch.md") || !slices.Contains(res3.Removed, ".agents/rules/worker-protocol.md") {
		t.Fatalf("expected legacy rule files removed on Force upgrade, got %+v", res3.Removed)
	}
	if _, err := os.Stat(legacyDir); !os.IsNotExist(err) {
		t.Fatalf("expected empty legacy .agents/rules dir to be removed, stat err=%v", err)
	}
	gotWorkers, _ := os.ReadFile(workersPath)
	if string(gotWorkers) != customWorkers {
		t.Fatalf("expected state/workers.json preserved on Force upgrade, got %q", string(gotWorkers))
	}
	gotPromptForce, _ := os.ReadFile(mgrPromptPath)
	if !strings.Contains(string(gotPromptForce), "/other/agent-feishu-hub") {
		t.Fatalf("expected force update to render new BinPath")
	}
}
