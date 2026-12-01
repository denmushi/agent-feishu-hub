package desk

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

//go:embed all:templates
var templatesFS embed.FS

// InitOptions configures initialization of the dedicated Antigravity Feishu desk workspace.
type InitOptions struct {
	Dir     string
	BinPath string
	Force   bool
}

// InitResult lists files created, overwritten, skipped, or removed during desk workspace initialization.
type InitResult struct {
	Dir     string   `json:"dir"`
	Created []string `json:"created,omitempty"`
	Updated []string `json:"updated,omitempty"`
	Skipped []string `json:"skipped,omitempty"`
	Removed []string `json:"removed,omitempty"`
}

var legacyRuleFiles = []string{
	".agents/rules/manager-dispatch.md",
	".agents/rules/worker-protocol.md",
}

// InitDesk materializes the embedded feishu-desk prompts, skills, and initial state/outputs directories.
// Existing files are preserved unless opts.Force is true (state/workers.json is always preserved if present).
func InitDesk(opts InitOptions) (InitResult, error) {
	dir := strings.TrimSpace(opts.Dir)
	if dir == "" {
		return InitResult{}, errors.New("desk directory is required")
	}
	if strings.HasPrefix(dir, "~/") || dir == "~" {
		home, err := os.UserHomeDir()
		if err != nil {
			return InitResult{}, fmt.Errorf("resolve home dir: %w", err)
		}
		if dir == "~" {
			dir = home
		} else {
			dir = filepath.Join(home, dir[2:])
		}
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return InitResult{}, fmt.Errorf("resolve desk path: %w", err)
	}

	binPath := strings.TrimSpace(opts.BinPath)
	if binPath == "" {
		binPath = "agent-feishu-hub"
	}

	res := InitResult{Dir: absDir}
	if err := os.MkdirAll(absDir, 0o755); err != nil {
		return res, fmt.Errorf("create desk dir %q: %w", absDir, err)
	}

	err = fs.WalkDir(templatesFS, "templates", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel := strings.TrimPrefix(path, "templates")
		rel = strings.TrimPrefix(rel, "/")
		if rel == "" {
			return nil
		}
		target := filepath.Join(absDir, filepath.FromSlash(rel))
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}

		raw, rerr := templatesFS.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		rendered := bytes.ReplaceAll(raw, []byte("{{BIN}}"), []byte(binPath))

		if _, serr := os.Stat(target); serr == nil {
			if !opts.Force || rel == "state/workers.json" {
				res.Skipped = append(res.Skipped, rel)
				return nil
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(target, rendered, 0o644); err != nil {
				return err
			}
			res.Updated = append(res.Updated, rel)
			return nil
		} else if !errors.Is(serr, os.ErrNotExist) {
			return serr
		}

		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(target, rendered, 0o644); err != nil {
			return err
		}
		res.Created = append(res.Created, rel)
		return nil
	})
	if err != nil {
		return res, fmt.Errorf("materialize desk workspace: %w", err)
	}

	if opts.Force {
		for _, rel := range legacyRuleFiles {
			legacyPath := filepath.Join(absDir, filepath.FromSlash(rel))
			if err := os.Remove(legacyPath); err == nil {
				res.Removed = append(res.Removed, rel)
			} else if !errors.Is(err, os.ErrNotExist) {
				return res, fmt.Errorf("remove legacy rule %q: %w", rel, err)
			}
		}
		legacyRulesDir := filepath.Join(absDir, ".agents", "rules")
		if entries, rerr := os.ReadDir(legacyRulesDir); rerr == nil && len(entries) == 0 {
			_ = os.Remove(legacyRulesDir)
		}
	}
	return res, nil
}
