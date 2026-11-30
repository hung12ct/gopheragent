// Package builder provides YAML-driven agent configuration and a global tool catalog.
package builder

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/skills"
	"github.com/hung12ct/gopheragent/pkg/tools"
	"gopkg.in/yaml.v3"
)

// AgentConfig represents the exact schema users map their YAML files to.
//
//	agent:
//	  name: "My Agent"                    # required
//	  description: "What this agent does" # optional
//	  model: "gpt-4o"                     # optional (informational)
//	  max_iterations: 15                  # optional (default: 15)
//	  emit_thoughts: true                 # optional (default: true)
//	  system_prompt: |                    # required
//	    You are a helpful assistant.
//	  tools_required:                     # optional
//	    - "web_search"
//	    - "read_url"
//	  knowledge_base: "./kb"              # optional — directory of reference
//	                                      # docs auto-appended to system_prompt
//	  skills:                             # optional — progressive disclosure
//	    sources:                          # catalog in the prompt, bodies on demand
//	      - "./skills"
type AgentConfig struct {
	Agent struct {
		Name          string   `yaml:"name"`
		Description   string   `yaml:"description"`
		Model         string   `yaml:"model"`
		MaxIterations int      `yaml:"max_iterations"`
		EmitThoughts  *bool    `yaml:"emit_thoughts,omitempty"`
		SystemPrompt  string   `yaml:"system_prompt"`
		ToolsRequired []string `yaml:"tools_required"`
		// KnowledgeBase, when non-empty, is a directory path (relative to
		// the YAML file's directory, or absolute) whose whitelisted text
		// files are concatenated and appended to SystemPrompt at build
		// time. See LoadKnowledgeBase for the file selection rules.
		KnowledgeBase string `yaml:"knowledge_base,omitempty"`
		// Skills, when set, loads skill directories whose catalog is
		// appended to SystemPrompt and whose activation tools are
		// registered alongside ToolsRequired. See SkillsConfig.
		Skills *SkillsConfig `yaml:"skills,omitempty"`
	} `yaml:"agent"`
}

// YAMLValidationError holds all validation issues found in the YAML config.
// Its Error() message lists every problem so the user can fix them all in one pass.
type YAMLValidationError struct {
	Path   string   // file path for context
	Issues []string // human-readable issue descriptions
}

func (e *YAMLValidationError) Error() string {
	return fmt.Sprintf("YAML validation failed for %q:\n  - %s", e.Path, strings.Join(e.Issues, "\n  - "))
}

// validateConfig checks the parsed config for common mistakes and returns
// a YAMLValidationError if any issues are found, or nil if valid.
func validateConfig(path string, config *AgentConfig, catalog *GlobalCatalog) error {
	var issues []string

	if config.Agent.Name == "" {
		issues = append(issues, "agent.name is required (give your agent a name)")
	}
	if config.Agent.SystemPrompt == "" {
		issues = append(issues, "agent.system_prompt is required (this tells the LLM how to behave)")
	}
	if config.Agent.MaxIterations < 0 {
		issues = append(issues, fmt.Sprintf("agent.max_iterations must be >= 0, got %d", config.Agent.MaxIterations))
	}
	if config.Agent.MaxIterations > 100 {
		issues = append(issues, fmt.Sprintf("agent.max_iterations=%d is unusually high (recommended: 5-20)", config.Agent.MaxIterations))
	}

	for i, toolName := range config.Agent.ToolsRequired {
		if strings.TrimSpace(toolName) == "" {
			issues = append(issues, fmt.Sprintf("agent.tools_required[%d] is empty — remove it or specify a tool name", i))
			continue
		}
		if catalog != nil {
			if _, err := catalog.Get(toolName); err != nil {
				available := catalog.ListNames()
				hint := ""
				if len(available) > 0 {
					hint = fmt.Sprintf(" (available tools: %s)", strings.Join(available, ", "))
				}
				issues = append(issues, fmt.Sprintf("agent.tools_required: %q not found in catalog%s — did you forget to register it?", toolName, hint))
			}
		}
	}

	seen := make(map[string]bool)
	for _, toolName := range config.Agent.ToolsRequired {
		if seen[toolName] {
			issues = append(issues, fmt.Sprintf("agent.tools_required: %q is listed twice — remove the duplicate", toolName))
		}
		seen[toolName] = true
	}

	issues = validateSkillsConfig(config.Agent.Skills, issues)

	if len(issues) > 0 {
		return &YAMLValidationError{Path: path, Issues: issues}
	}
	return nil
}

// BuildFromYAML reads a YAML config file, validates it, resolves tools from the
// catalog, and returns a fully wired AgentLoop ready to run.
//
// Returns clear, actionable error messages when the YAML has issues — designed
// so non-engineers (PMs, ops) can fix problems without reading Go code.
//
// llm: the LLM provider to use. If nil, falls back to MockProvider (useful for tests).
// hook: optional before-hook middleware. Pass nil if not needed.
//
// Session manager defaults to InMemSessionManager.
// For persistent sessions (survives restarts), use BuildFromYAMLWithSession and
// pass a MySQLSessionManager or FileSessionManager.
func BuildFromYAML(yamlPath string, catalog *GlobalCatalog, llm agent.LLMProvider, hook agent.Hook) (*agent.AgentLoop, *history.InMemSessionManager, AgentConfig, error) {
	loop, sm, cfg, err := buildFromYAML(context.Background(), yamlPath, catalog, llm, hook, nil)
	if err != nil {
		return nil, nil, cfg, err
	}
	inMem, _ := sm.(*history.InMemSessionManager)
	return loop, inMem, cfg, nil
}

// BuildFromYAMLContext is BuildFromYAML with a context.
//
// Use it when the config declares agent.skills: loading reads the
// filesystem, and this is the only variant that can cancel that work or
// carry a deadline into it. sm may be nil to get the default
// InMemSessionManager.
//
// The other Build functions remain available unchanged and pass
// context.Background().
func BuildFromYAMLContext(ctx context.Context, yamlPath string, catalog *GlobalCatalog, llm agent.LLMProvider, hook agent.Hook, sm agent.SessionManager) (*agent.AgentLoop, agent.SessionManager, AgentConfig, error) {
	return buildFromYAML(ctx, yamlPath, catalog, llm, hook, sm)
}

// BuildFromYAMLBytesContext is BuildFromYAMLBytes with a context. See
// BuildFromYAMLContext for when the context matters.
func BuildFromYAMLBytesContext(ctx context.Context, data []byte, baseDir string, catalog *GlobalCatalog, llm agent.LLMProvider, hook agent.Hook, sm agent.SessionManager) (*agent.AgentLoop, agent.SessionManager, AgentConfig, error) {
	return buildFromYAMLBytes(ctx, data, baseDir, catalog, llm, hook, sm)
}

// BuildFromConfigContext is BuildFromConfig with a context. See
// BuildFromYAMLContext for when the context matters.
func BuildFromConfigContext(ctx context.Context, config AgentConfig, baseDir string, catalog *GlobalCatalog, llm agent.LLMProvider, hook agent.Hook, sm agent.SessionManager) (*agent.AgentLoop, agent.SessionManager, AgentConfig, error) {
	return buildFromConfig(ctx, config, baseDir, "<config>", catalog, llm, hook, sm)
}

// ParseYAMLConfigContext is ParseYAMLConfig with a context, for configs that
// declare agent.skills.
func ParseYAMLConfigContext(ctx context.Context, yamlPath string) (AgentConfig, error) {
	config, err := readYAMLFile(yamlPath)
	if err != nil {
		return config, err
	}
	config, _, err = resolvePrompt(ctx, config, filepath.Dir(yamlPath))
	return config, err
}

// ParseYAMLBytesContext is ParseYAMLBytes with a context.
//
// This is the //go:embed route, so it is the one a config with agent.skills
// is most likely to take: pass the directory the skill paths resolve against
// as baseDir.
func ParseYAMLBytesContext(ctx context.Context, data []byte, baseDir string) (AgentConfig, error) {
	config, err := unmarshalYAMLBytes(data)
	if err != nil {
		return config, err
	}
	config, _, err = resolvePrompt(ctx, config, baseDir)
	return config, err
}

// BuildFromYAMLWithSession is like BuildFromYAML but accepts any SessionManager —
// use this for production deployments where sessions must survive server restarts:
//
//	// MySQL-backed (persistent):
//	sm, _ := history.NewMySQLSessionManager(db, config.Agent.SystemPrompt)
//	loop, _, cfg, err := builder.BuildFromYAMLWithSession("agent.yaml", catalog, provider, nil, sm)
//
//	// File-backed (persistent, no DB required):
//	sm, _ := history.NewFileSessionManager("./sessions", config.Agent.SystemPrompt)
//	loop, _, cfg, err := builder.BuildFromYAMLWithSession("agent.yaml", catalog, provider, nil, sm)
//
// Pass nil to fall back to the default InMemSessionManager.
func BuildFromYAMLWithSession(yamlPath string, catalog *GlobalCatalog, llm agent.LLMProvider, hook agent.Hook, sm agent.SessionManager) (*agent.AgentLoop, agent.SessionManager, AgentConfig, error) {
	return buildFromYAML(context.Background(), yamlPath, catalog, llm, hook, sm)
}

// BuildFromYAMLBytes is like BuildFromYAML but reads the YAML document from an
// in-memory byte slice. Use this with Go's //go:embed to ship a single binary
// without an on-disk YAML file:
//
//	//go:embed agent.yaml
//	var agentYAML []byte
//
//	loop, _, cfg, err := builder.BuildFromYAMLBytes(agentYAML, "", catalog, provider, nil)
//
// baseDir, when non-empty, is used to resolve a relative knowledge_base path.
// Pass "" when the YAML has no knowledge_base or when knowledge_base is absolute.
func BuildFromYAMLBytes(data []byte, baseDir string, catalog *GlobalCatalog, llm agent.LLMProvider, hook agent.Hook) (*agent.AgentLoop, *history.InMemSessionManager, AgentConfig, error) {
	loop, sm, cfg, err := buildFromYAMLBytes(context.Background(), data, baseDir, catalog, llm, hook, nil)
	if err != nil {
		return nil, nil, cfg, err
	}
	inMem, _ := sm.(*history.InMemSessionManager)
	return loop, inMem, cfg, nil
}

// BuildFromYAMLBytesWithSession is the session-aware variant of BuildFromYAMLBytes.
func BuildFromYAMLBytesWithSession(data []byte, baseDir string, catalog *GlobalCatalog, llm agent.LLMProvider, hook agent.Hook, sm agent.SessionManager) (*agent.AgentLoop, agent.SessionManager, AgentConfig, error) {
	return buildFromYAMLBytes(context.Background(), data, baseDir, catalog, llm, hook, sm)
}

// BuildFromConfig builds an agent from an already-parsed AgentConfig. Use this
// when the config is produced programmatically (envvars, a UI, or a non-YAML
// config format) and the YAML loader is not involved.
//
// baseDir behaves the same as in BuildFromYAMLBytes.
func BuildFromConfig(config AgentConfig, baseDir string, catalog *GlobalCatalog, llm agent.LLMProvider, hook agent.Hook) (*agent.AgentLoop, *history.InMemSessionManager, AgentConfig, error) {
	loop, sm, cfg, err := buildFromConfig(context.Background(), config, baseDir, "<config>", catalog, llm, hook, nil)
	if err != nil {
		return nil, nil, cfg, err
	}
	inMem, _ := sm.(*history.InMemSessionManager)
	return loop, inMem, cfg, nil
}

// BuildFromConfigWithSession is the session-aware variant of BuildFromConfig.
func BuildFromConfigWithSession(config AgentConfig, baseDir string, catalog *GlobalCatalog, llm agent.LLMProvider, hook agent.Hook, sm agent.SessionManager) (*agent.AgentLoop, agent.SessionManager, AgentConfig, error) {
	return buildFromConfig(context.Background(), config, baseDir, "<config>", catalog, llm, hook, sm)
}

// ParseYAMLConfig reads and validates a YAML config file without building the agent.
// Useful when you need the system prompt before constructing the session manager.
//
// When the config declares knowledge_base, ParseYAMLConfig resolves the dir
// relative to yamlPath and returns SystemPrompt with the KB block already
// appended — downstream session managers receive the same final prompt
// whether callers take this shortcut or go through buildFromYAML.
func ParseYAMLConfig(yamlPath string) (AgentConfig, error) {
	return ParseYAMLConfigContext(context.Background(), yamlPath)
}

// readYAMLFile reads and unmarshals a config file. Shared by ParseYAMLConfig
// and its context variant so both report identical errors.
func readYAMLFile(yamlPath string) (AgentConfig, error) {
	var config AgentConfig
	data, err := os.ReadFile(yamlPath)
	if err != nil {
		return config, fmt.Errorf("cannot read %q: %w", yamlPath, err)
	}
	if err := yaml.Unmarshal(data, &config); err != nil {
		return config, fmt.Errorf("invalid YAML syntax in %q: %w", yamlPath, err)
	}
	return config, nil
}

// ParseYAMLBytes is the bytes counterpart to ParseYAMLConfig. Use it when the
// YAML document comes from //go:embed or any other in-memory source.
//
// baseDir, when non-empty, is used to resolve a relative knowledge_base path.
// Pass "" when the YAML has no knowledge_base or when knowledge_base is absolute.
func ParseYAMLBytes(data []byte, baseDir string) (AgentConfig, error) {
	return ParseYAMLBytesContext(context.Background(), data, baseDir)
}

// unmarshalYAMLBytes parses an in-memory config document. Shared by
// ParseYAMLBytes and its context variant so both report identical errors.
func unmarshalYAMLBytes(data []byte) (AgentConfig, error) {
	var config AgentConfig
	if err := yaml.Unmarshal(data, &config); err != nil {
		return config, fmt.Errorf("invalid YAML syntax in embedded bytes: %w", err)
	}
	return config, nil
}

// resolvePrompt applies every system-prompt augmentation the config
// declares and is the single source of truth for all of them.
//
// It must stay the only place that builds the final prompt. Callers reach
// the prompt by two routes — ParseYAMLConfig, for constructing a session
// manager before the loop, and buildFromConfig — and an augmentation added
// to one route only would silently change behavior based on which session
// backend the adopter chose.
//
// Relative paths resolve against baseDir; absolute paths pass through
// unchanged. An empty baseDir with a relative path is an error rather than
// a silent resolve against the process working directory.
func resolvePrompt(ctx context.Context, config AgentConfig, baseDir string) (AgentConfig, *skills.Set, error) {
	if config.Agent.KnowledgeBase != "" {
		kbDir := config.Agent.KnowledgeBase
		if !filepath.IsAbs(kbDir) {
			if baseDir == "" {
				return config, nil, fmt.Errorf("agent.knowledge_base %q is relative but no baseDir was provided — pass baseDir or use an absolute path", kbDir)
			}
			kbDir = filepath.Join(baseDir, kbDir)
		}
		augmented, err := WithKnowledgeBase(config.Agent.SystemPrompt, kbDir)
		if err != nil {
			return config, nil, err
		}
		config.Agent.SystemPrompt = augmented
	}

	set, err := resolveSkills(ctx, config.Agent.Skills, baseDir)
	if err != nil {
		return config, nil, err
	}
	config.Agent.SystemPrompt = WithSkillCatalog(config.Agent.SystemPrompt, set)
	return config, set, nil
}

// buildFromYAML reads and parses a YAML file, then delegates to buildFromConfig.
func buildFromYAML(ctx context.Context, yamlPath string, catalog *GlobalCatalog, llm agent.LLMProvider, hook agent.Hook, sm agent.SessionManager) (*agent.AgentLoop, agent.SessionManager, AgentConfig, error) {
	var config AgentConfig
	data, err := os.ReadFile(yamlPath)
	if err != nil {
		return nil, nil, config, fmt.Errorf("cannot read %q: %w — check the file path", yamlPath, err)
	}
	if err := yaml.Unmarshal(data, &config); err != nil {
		return nil, nil, config, fmt.Errorf("invalid YAML syntax in %q: %w — check indentation and formatting", yamlPath, err)
	}
	return buildFromConfig(ctx, config, filepath.Dir(yamlPath), yamlPath, catalog, llm, hook, sm)
}

// buildFromYAMLBytes parses YAML from an in-memory buffer, then delegates to buildFromConfig.
func buildFromYAMLBytes(ctx context.Context, data []byte, baseDir string, catalog *GlobalCatalog, llm agent.LLMProvider, hook agent.Hook, sm agent.SessionManager) (*agent.AgentLoop, agent.SessionManager, AgentConfig, error) {
	var config AgentConfig
	if err := yaml.Unmarshal(data, &config); err != nil {
		return nil, nil, config, fmt.Errorf("invalid YAML syntax in embedded bytes: %w — check indentation and formatting", err)
	}
	return buildFromConfig(ctx, config, baseDir, "<bytes>", catalog, llm, hook, sm)
}

// buildRegistry registers the config's tools_required entries, wrapped in the
// catalog's middleware, followed by the skill activation tools.
func buildRegistry(config AgentConfig, catalog *GlobalCatalog, set *skills.Set) (*tools.Registry, error) {
	registry := tools.NewRegistry()
	for _, toolName := range config.Agent.ToolsRequired {
		tool, _ := catalog.Get(toolName) // already validated above
		if err := registry.Register(catalog.wrap(tool)); err != nil {
			return nil, err
		}
	}
	// Registered here rather than left to the caller so the tool enum
	// always matches the catalog that just went into the system prompt.
	// Wrapping through the global catalog keeps skill activations visible
	// to any middleware registered with GlobalCatalog.Use — otel spans in
	// particular would otherwise skip them silently.
	if err := registerSkillTools(registry, catalog, set); err != nil {
		return nil, err
	}
	return registry, nil
}

// buildFromConfig is the shared core: validate, resolve knowledge_base, register
// tools, and wire the AgentLoop. sourceLabel is used only in error messages
// (typically a file path, "<bytes>", or "<config>").
func buildFromConfig(ctx context.Context, config AgentConfig, baseDir string, sourceLabel string, catalog *GlobalCatalog, llm agent.LLMProvider, hook agent.Hook, sm agent.SessionManager) (*agent.AgentLoop, agent.SessionManager, AgentConfig, error) {
	if err := validateConfig(sourceLabel, &config, catalog); err != nil {
		return nil, nil, config, err
	}

	// Shared with ParseYAMLConfig and ParseYAMLBytes. Both routes must
	// produce the same prompt: the documented persistent-session workflow
	// builds its SessionManager from ParseYAMLConfig's SystemPrompt and then
	// builds the loop separately, so any augmentation applied on only one
	// side gives File- and MySQL-backed adopters a different system prompt
	// from in-memory ones.
	config, skillSet, err := resolvePrompt(ctx, config, baseDir)
	if err != nil {
		return nil, nil, config, err
	}

	registry, err := buildRegistry(config, catalog, skillSet)
	if err != nil {
		return nil, nil, config, fmt.Errorf("builder: %s: %w", sourceLabel, err)
	}

	if llm == nil {
		llm = agent.NewMockProvider()
	}
	if sm == nil {
		sm = history.NewInMemSessionManager(config.Agent.SystemPrompt)
	}

	var loop *agent.AgentLoop
	if hook != nil {
		loop = agent.NewAgentLoop(sm, registry, llm, hook)
	} else {
		loop = agent.NewAgentLoop(sm, registry, llm)
	}

	if config.Agent.MaxIterations > 0 {
		loop.MaxIters = config.Agent.MaxIterations
	}
	if config.Agent.EmitThoughts != nil {
		loop.EmitThoughts = *config.Agent.EmitThoughts
	}
	loop.Configure(agent.WithAgentName(config.Agent.Name))

	return loop, sm, config, nil
}
