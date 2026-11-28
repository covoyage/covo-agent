package approval

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/covoyage/covo-agent/internal/cli"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
	"gopkg.in/yaml.v3"
)

type RuleAction string

const (
	RuleAllow      RuleAction = "allow"
	RuleDeny       RuleAction = "deny"
	RulePromptUser RuleAction = "prompt-user"
)

type rule struct {
	action  RuleAction
	pattern string
}

type PolicyEngine struct {
	mu                sync.RWMutex
	rules             []rule
	canonicalMatching bool
}

type policyFile struct {
	CanonicalMatching bool            `yaml:"canonical_matching,omitempty"`
	Allow             []string        `yaml:"allow,omitempty"`
	Deny              []string        `yaml:"deny,omitempty"`
	PromptUser        []string        `yaml:"prompt_user,omitempty"` // literal command prefixes, not path globs
	Tools             *toolPolicyFile `yaml:"tools,omitempty"`
	Paths             *pathPolicyFile `yaml:"paths,omitempty"`
}

// toolPolicyFile defines tool-level allow/deny rules using group aliases.
// Group aliases (e.g. "edit") expand to all concrete tool names in that group.
// Individual tool names (e.g. "edit_block") also work.
//
// Example YAML:
//
//	tools:
//	  deny:
//	    - edit      # blocks all file-mutation tools
//	    - bash      # blocks bash/process
//	  allow:
//	    - read      # explicitly allows read-only tools
type toolPolicyFile struct {
	Allow []string `yaml:"allow,omitempty"`
	Deny  []string `yaml:"deny,omitempty"`
}

// toolGroupRules holds compiled tool-level rules after group expansion.
type toolGroupRules struct {
	allow map[string]bool // expanded tool names that are explicitly allowed
	deny  map[string]bool // expanded tool names that are explicitly denied
}

type policySnapshot struct {
	commands *PolicyEngine
	tools    toolGroupRules
	paths    []pathRule
}

func readPolicySnapshot(path string) (*policySnapshot, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var file policyFile
	if err := yaml.Unmarshal(data, &file); err != nil {
		return nil, err
	}
	snapshot := &policySnapshot{
		commands: &PolicyEngine{canonicalMatching: file.CanonicalMatching},
		paths:    compilePathRules(file.Paths),
	}
	checkpoints, err := compilePromptUserRules(file.PromptUser)
	if err != nil {
		return nil, err
	}
	snapshot.commands.rules = append(snapshot.commands.rules, checkpoints...)
	for _, pattern := range file.Allow {
		snapshot.commands.rules = append(snapshot.commands.rules, rule{action: RuleAllow, pattern: pattern})
	}
	for _, pattern := range file.Deny {
		snapshot.commands.rules = append(snapshot.commands.rules, rule{action: RuleDeny, pattern: pattern})
	}
	if file.Tools != nil {
		snapshot.tools = toolGroupRules{allow: expandToolNames(file.Tools.Allow), deny: expandToolNames(file.Tools.Deny)}
	}
	return snapshot, nil
}

func (s *System) LoadPolicyFromDirs(dirs ...string) error {
	snapshot := &policySnapshot{commands: &PolicyEngine{}}
	if cli.IsEnabled("exec-policy") {
		for _, dir := range dirs {
			found := false
			for _, name := range []string{"policy.yaml", ".covo-agent-policy.yaml"} {
				path := filepath.Join(dir, name)
				if _, err := os.Stat(path); os.IsNotExist(err) {
					continue
				} else if err != nil {
					return err
				}
				var err error
				snapshot, err = readPolicySnapshot(path)
				if err != nil {
					return fmt.Errorf("load policy %s: %w", path, err)
				}
				found = true
				break
			}
			if found {
				break
			}
		}
	}
	s.mu.Lock()
	s.policy = snapshot
	s.mu.Unlock()
	return nil
}

func (s *System) policySnapshot() *policySnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.policy
}

// toolGroups maps a group alias to the concrete tool names it covers.
// This lets users write "edit" in policy.yaml instead of listing every
// file-mutation tool variant.
var toolGroups = map[string][]string{
	"edit": {"write_file", "write", "edit_block", "edit", "apply_patch", "patch", "move", "delete_file", "str_replace_editor"},
	"bash": {"bash", "process"},
	"net":  {"web_fetch", "web_search", "browser"},
	"git":  {"git_commit", "git_push"},
	"read": {"read", "read_file", "glob", "grep", "ls"},
}

var globalPolicy = &PolicyEngine{}

// globalToolPolicy holds the compiled tool-level rules loaded from policy.yaml.
var globalToolPolicy = &toolPolicyRulesStore{}

type toolPolicyRulesStore struct {
	mu    sync.RWMutex
	rules toolGroupRules
}

func LoadPolicy(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read policy: %w", err)
	}
	var pf policyFile
	if err := yaml.Unmarshal(data, &pf); err != nil {
		return fmt.Errorf("parse policy: %w", err)
	}
	var rules []rule
	checkpoints, err := compilePromptUserRules(pf.PromptUser)
	if err != nil {
		return err
	}
	rules = append(rules, checkpoints...)
	for _, p := range pf.Allow {
		rules = append(rules, rule{action: RuleAllow, pattern: p})
	}
	for _, p := range pf.Deny {
		rules = append(rules, rule{action: RuleDeny, pattern: p})
	}
	globalPolicy.mu.Lock()
	globalPolicy.rules = rules
	globalPolicy.canonicalMatching = pf.CanonicalMatching
	globalPolicy.mu.Unlock()

	// Compile tool-level rules from the tools section.
	if pf.Tools != nil {
		compiled := toolGroupRules{
			allow: expandToolNames(pf.Tools.Allow),
			deny:  expandToolNames(pf.Tools.Deny),
		}
		globalToolPolicy.mu.Lock()
		globalToolPolicy.rules = compiled
		globalToolPolicy.mu.Unlock()
	}

	// Compile path-based rules from the paths section.
	// This adds glob-based permission matching: Edit(**/*.rs), Read(src/**), etc.
	loadPathRules(pf.Paths)
	return nil
}

// expandToolNames takes a list of group aliases and/or individual tool names
// and returns the set of concrete tool names they cover.
func expandToolNames(entries []string) map[string]bool {
	result := make(map[string]bool)
	for _, entry := range entries {
		entry = strings.ToLower(strings.TrimSpace(entry))
		if entry == "" {
			continue
		}
		// If it's a known group alias, expand it.
		if members, ok := toolGroups[entry]; ok {
			for _, m := range members {
				result[m] = true
			}
		} else {
			// Treat as an individual tool name.
			result[entry] = true
		}
	}
	return result
}

func LoadPolicyFromDirs(dirs ...string) {
	if !cli.IsEnabled("exec-policy") {
		return
	}
	for _, dir := range dirs {
		path := filepath.Join(dir, "policy.yaml")
		if _, err := os.Stat(path); err == nil {
			LoadPolicy(path)
			return
		}
		path = filepath.Join(dir, ".covo-agent-policy.yaml")
		if _, err := os.Stat(path); err == nil {
			LoadPolicy(path)
			return
		}
	}
}

func canonicalFold(s string) string {
	return norm.NFC.String(cases.Fold().String(norm.NFC.String(s)))
}

func (pe *PolicyEngine) check(command string) (RuleAction, string, bool) {
	pe.mu.RLock()
	defer pe.mu.RUnlock()
	if len(pe.rules) == 0 {
		return "", "", false
	}
	cmd := strings.TrimSpace(command)
	canonical := pe.canonicalMatching
	// Deny takes precedence, then fresh checkpoints, then ordinary allows.
	// This ensures that a command matching both an allow and a deny pattern
	// is always denied.
	for _, r := range pe.rules {
		if r.action == RuleDeny && matchPolicyWithMode(cmd, r.pattern, canonical) {
			return r.action, r.pattern, true
		}
	}
	for _, r := range pe.rules {
		if r.action == RulePromptUser && matchPromptUserPrefix(cmd, r.pattern, canonical) {
			return r.action, r.pattern, true
		}
	}
	for _, r := range pe.rules {
		if r.action == RuleAllow && matchPolicyWithMode(cmd, r.pattern, canonical) {
			return r.action, r.pattern, true
		}
	}
	return "", "", false
}

func matchPromptUserPrefix(cmd, prefix string, canonical bool) bool {
	if !canonical {
		return strings.HasPrefix(cmd, prefix)
	}
	return strings.HasPrefix(canonicalFold(cmd), canonicalFold(prefix))
}

func matchPolicy(command, pattern string) bool {
	return matchPolicyWithMode(command, pattern, false)
}

func matchPolicyWithMode(command, pattern string, canonical bool) bool {
	if canonical {
		command = canonicalFold(command)
		pattern = canonicalFold(pattern)
	}
	if strings.HasPrefix(pattern, "/") {
		return matchPathGlob(command, pattern)
	}
	if strings.Contains(pattern, " ") {
		return matchGlob(command, pattern)
	}
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return false
	}
	firstWord := fields[0]
	return matchGlob(firstWord, pattern)
}

func matchGlob(text, pattern string) bool {
	matched, err := filepath.Match(pattern, text)
	if err != nil {
		return false
	}
	return matched
}

func matchPathGlob(command, pattern string) bool {
	for _, field := range strings.Fields(command) {
		if matchGlob(field, pattern) {
			return true
		}
	}
	return false
}

func (s *System) CheckPolicy(command string) *Decision {
	if !cli.IsEnabled("exec-policy") {
		return nil
	}
	engine := globalPolicy
	if snapshot := s.policySnapshot(); snapshot != nil {
		engine = snapshot.commands
	}
	action, pattern, matched := engine.check(command)
	if !matched {
		return nil
	}
	switch action {
	case RulePromptUser:
		return &Decision{RequiresHuman: true, Description: pattern, Message: "fresh one-time human checkpoint required by policy: " + pattern}
	case RuleDeny:
		s.logger.Warn("approval: policy denied", "pattern", pattern, "command_preview", truncate(command, 200))
		return &Decision{
			Approved:    false,
			Description: fmt.Sprintf("BLOCKED by policy rule: %s %s", action, pattern),
			Message:     fmt.Sprintf("BLOCKED by policy rule: %s %s", action, pattern),
		}

	case RuleAllow:
		s.logger.Debug("approval: policy allowed", "pattern", pattern, "command_preview", truncate(command, 200))
		return &Decision{
			Approved: true,
		}
	}
	return nil
}

func compilePromptUserRules(patterns []string) ([]rule, error) {
	var rules []rule
	for _, pattern := range patterns {
		if strings.ContainsAny(pattern, "*?[]\x00\r\n") {
			return nil, fmt.Errorf("prompt_user requires a single-line literal command prefix, not a glob: %q", pattern)
		}
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			return nil, fmt.Errorf("prompt_user command prefix must not be empty")
		}
		rules = append(rules, rule{action: RulePromptUser, pattern: pattern})
	}
	return rules, nil
}

// CheckToolPolicy evaluates deny/allow rules after group expansion.
// Deny wins if a tool occurs in both lists.
func (s *System) CheckToolPolicy(toolName string) *Decision {
	if !cli.IsEnabled("exec-policy") {
		return nil
	}
	toolName = strings.ToLower(toolName)
	globalToolPolicy.mu.RLock()
	rules := globalToolPolicy.rules
	globalToolPolicy.mu.RUnlock()
	if snapshot := s.policySnapshot(); snapshot != nil {
		rules = snapshot.tools
	}

	if len(rules.deny) == 0 && len(rules.allow) == 0 {
		return nil
	}

	// Deny takes precedence.
	if rules.deny[toolName] {
		s.logger.Warn("approval: tool policy denied", "tool", toolName)
		return &Decision{
			Approved:    false,
			Description: fmt.Sprintf("BLOCKED by tool policy: %s is denied", toolName),
			Message:     fmt.Sprintf("BLOCKED by tool policy: %s is denied", toolName),
		}
	}
	if rules.allow[toolName] {
		s.logger.Debug("approval: tool policy allowed", "tool", toolName)
		return &Decision{Approved: true}
	}
	return nil
}
