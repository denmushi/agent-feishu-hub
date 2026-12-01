package driver

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/denmushi/agent-feishu-hub/internal/config"
	"github.com/denmushi/agent-feishu-hub/internal/model"
	"gopkg.in/yaml.v3"
)

// Capabilities declares optional runtime features supported by a Driver adapter.
type Capabilities struct {
	SupportsLiveInject bool
}

// CheckResult describes whether a local driver adapter is ready to run on this machine.
type CheckResult struct {
	OK      bool
	Summary string
	Hint    string
}

// Driver executes a routed task against a concrete local agent runtime.
type Driver interface {
	Name() string
	Capabilities() Capabilities
	Run(ctx context.Context, task model.DispatchTask, onEvent func(model.TaskEvent)) (model.TaskEvent, error)
	Check(ctx context.Context) CheckResult
}

// BuildContext provides everything an adapter factory needs to construct and validate a Driver.
type BuildContext struct {
	AgentID string
	Config  config.AgentConfig
	BaseDir string
}

// Factory constructs a Driver instance from a BuildContext.
type Factory func(ctx BuildContext) (Driver, error)

var (
	registryMu sync.RWMutex
	registry   = make(map[string]Factory)
)

// Register registers a named driver adapter factory (typically called in each adapter's init()).
func Register(name string, factory Factory) {
	name = strings.TrimSpace(name)
	if name == "" || factory == nil {
		panic("driver.Register requires non-empty name and factory")
	}
	registryMu.Lock()
	registry[name] = factory
	registryMu.Unlock()
}

// Build instantiates the registered driver adapter configured in ctx.Config.Driver.
func Build(ctx BuildContext) (Driver, error) {
	name := strings.TrimSpace(ctx.Config.Driver)
	if name == "" {
		name = config.DriverAGY
	}
	registryMu.RLock()
	factory, ok := registry[name]
	registryMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("agent %q references unknown driver %q (registered: %s)",
			ctx.AgentID, name, strings.Join(RegisteredNames(), ", "))
	}
	return factory(ctx)
}

// RegisteredNames returns all registered driver adapter names sorted alphabetically.
func RegisteredNames() []string {
	registryMu.RLock()
	names := make([]string, 0, len(registry))
	for name := range registry {
		names = append(names, name)
	}
	registryMu.RUnlock()
	sort.Strings(names)
	return names
}

// DecodeOptions strictly decodes a YAML options subtree into dst, rejecting unknown fields.
func DecodeOptions(node yaml.Node, dst any) error {
	if node.IsZero() {
		return nil
	}
	raw, err := yaml.Marshal(&node)
	if err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid driver options: %w", err)
	}
	return nil
}

func resolveExecutable(binary, defaultName string, extraCandidates []string) (string, error) {
	if strings.TrimSpace(binary) == "" {
		binary = defaultName
	}
	if strings.ContainsRune(binary, filepath.Separator) {
		info, err := os.Stat(binary)
		if err != nil || info.IsDir() {
			return "", fmt.Errorf("binary not found at %q", binary)
		}
		if info.Mode()&0o111 == 0 {
			return "", fmt.Errorf("binary %q is not executable", binary)
		}
		return binary, nil
	}
	if found, err := exec.LookPath(binary); err == nil {
		return found, nil
	}
	if binary == defaultName {
		for _, c := range extraCandidates {
			if info, err := os.Stat(c); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
				return c, nil
			}
		}
	}
	return "", fmt.Errorf("binary %q not found in PATH or fallback locations", binary)
}
