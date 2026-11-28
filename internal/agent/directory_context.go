package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/covoyage/covo-agent/internal/agent/approval"
	"github.com/covoyage/covo-agent/internal/toolbinding"
	"github.com/covoyage/covo-agent/internal/tools/capability"
	"github.com/covoyage/covo-agent/internal/tools/fileops"
	"github.com/covoyage/covonaut/agentcore"
)

type directoryContextScope struct {
	core    *agentcore.Agent
	session string
	version uint64
	backend *fileBackend
	workDir string
}

type directoryDelivery struct {
	scope   directoryContextScope
	message agentcore.Message
	names   []string
}

type directoryContext struct {
	mu       sync.Mutex
	ca       *CovoAgent
	scope    directoryContextScope
	tracker  *SubdirectoryHintTracker
	pending  map[string]instructionSource
	observed map[string]agentcore.Message
	active   map[*agentcore.ProviderRequest]directoryDelivery
}

func (d *directoryContext) currentScope() directoryContextScope {
	scope := directoryContextScope{core: d.ca.core, workDir: d.ca.workDir}
	if d.ca.sessionMgr != nil {
		scope.session, scope.version = d.ca.sessionMgr.CurrentIdentity()
	}
	if d.ca.fsOps != nil {
		scope.backend = d.ca.fsOps.backend.Load()
	}
	return scope
}

func (d *directoryContext) syncScope() {
	scope := d.currentScope()
	if d.tracker != nil && scope == d.scope {
		return
	}
	d.scope = scope
	d.tracker = NewSubdirectoryHintTracker(scope.workDir)
	d.tracker.canRead = d.checkRead
	d.pending = make(map[string]instructionSource)
	d.observed = make(map[string]agentcore.Message)
	d.active = make(map[*agentcore.ProviderRequest]directoryDelivery)
}

func (d *directoryContext) checkRead(path string) error {
	if err := d.ca.CheckReadSafe(path); err != nil {
		return err
	}
	if system := d.ca.approvalSystem; system != nil {
		if decision := system.CheckToolPolicy("read"); decision != nil && !decision.Approved {
			return fmt.Errorf("implicit instruction read requires explicit access: %s", decision.Message)
		}
		relative, err := filepath.Rel(d.tracker.workingDir, path)
		if err != nil {
			return err
		}
		physical, err := filepath.EvalSymlinks(path)
		if err != nil {
			return err
		}
		physicalRelative, err := filepath.Rel(d.tracker.workingDir, physical)
		if err != nil {
			return err
		}
		for _, candidate := range []string{path, relative, physical, physicalRelative} {
			args, err := json.Marshal(map[string]string{"path": candidate})
			if err != nil {
				return err
			}
			if decision := system.CheckPathPolicy("read", args); decision != nil && !decision.Approved {
				return fmt.Errorf("implicit instruction read requires explicit access: %s", decision.Message)
			}
		}
	}
	return nil
}

func (ca *CovoAgent) directoryHintsBeforeHook() agentcore.BeforeHook {
	return func(ctx context.Context, hc *agentcore.HookContext) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		d := ca.directoryHints
		d.mu.Lock()
		defer d.mu.Unlock()
		if ca.readTracker != nil {
			ca.readTracker.backendMu.RLock()
			defer ca.readTracker.backendMu.RUnlock()
		}
		d.syncScope()
		if ca.baseCfg.Remote != nil || d.scope.backend == nil {
			return nil
		}
		if _, local := (*d.scope.backend).(localFileBackend); !local {
			return nil
		}
		var input any
		if err := json.Unmarshal(hc.Arguments, &input); err != nil {
			return fmt.Errorf("directory instruction discovery: %w", err)
		}
		args, object := input.(map[string]any)
		if !object {
			return nil // Scalar-input tools have no discoverable filesystem targets.
		}
		var metadata capability.Metadata
		if tool, ok := toolbinding.Get(ctx, ca.core, hc.ToolName); ok {
			metadata, _ = capability.Lookup(tool)
		}
		if metadata.ReadParam == "" && metadata.Kind != capability.Write && !commandTools[hc.ToolName] {
			return nil
		}
		if metadata.ReadParam != "" {
			args["mutation_target_read"] = args[metadata.ReadParam]
		}
		if metadata.Patch {
			patch, _ := args["patch"].(string)
			workspace, _ := args["workspace_dir"].(string)
			if workspace == "" {
				workspace = ca.workDir
			}
			paths, err := fileops.PatchPaths(patch, workspace)
			if err != nil {
				return err
			}
			for i, path := range paths {
				args[fmt.Sprintf("mutation_target_%d", i)] = path
			}
		} else if len(metadata.WriteParams) > 0 {
			paths, err := metadata.Paths(hc.Arguments)
			if err != nil {
				return err
			}
			for i, path := range paths {
				args[fmt.Sprintf("mutation_target_%d", i)] = path
			}
		}
		d.tracker.mu.Lock()
		defer d.tracker.mu.Unlock()
		dirs := d.tracker.extractDirectories(hc.ToolName, args)
		if len(d.observed) > 0 && len(dirs) > 0 && ca.core != nil {
			liveMessages := ca.core.State().Messages()
			for _, dir := range dirs {
				prev, wasObserved := d.observed[dir]
				if !wasObserved {
					continue
				}
				stillPresent := false
				for _, m := range liveMessages {
					if sameExternalContext(m, prev) {
						stillPresent = true
						break
					}
				}
				if !stillPresent {
					delete(d.observed, dir)
					delete(d.tracker.loadedDirs, dir)
				}
			}
		}
		reviewPending := false
		for _, dir := range dirs {
			if source, ok := d.tracker.loadHintsForDirectory(dir); ok {
				source.info.Delivery = "pending"
				d.pending[dir] = source
				info := source.info
				info.Status, info.Reason = "pending", "awaiting a successful model request"
				info.LimitBytes = maxHintBytes
				d.tracker.reports[info.Name] = info
			}
			_, pending := d.pending[dir]
			reviewPending = reviewPending || pending
		}
		if reviewPending && approval.RequiresApproval(capability.WithMetadata(ctx, metadata), hc.ToolName, hc.Arguments) {
			return fmt.Errorf("directory instructions await model review; tool %q was not executed. Review the forthcoming covo_project_context data and retry", hc.ToolName)
		}
		return nil
	}
}

type directoryContextHook struct {
	agentcore.BaseLifecycleHook
	ca *CovoAgent
}

func (h *directoryContextHook) BeforeModelCall(ctx context.Context, arc *agentcore.AgentRunContext, call *agentcore.ModelCallContext) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if call == nil || call.Request == nil || arc == nil || arc.Agent != h.ca.core {
		return fmt.Errorf("directory instruction delivery: model request identity unavailable")
	}
	d := h.ca.directoryHints
	d.mu.Lock()
	defer d.mu.Unlock()
	d.syncScope()
	var dirs []string
	for dir := range d.pending {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	var sources []instructionSource
	for _, dir := range dirs {
		sources = append(sources, d.pending[dir])
	}
	if len(sources) == 0 {
		return nil
	}
	var encodingErr error
	outer := func(text string) string {
		message, err := NewExternalContextMessage(ProjectContextName, text)
		if err != nil {
			encodingErr = err
		}
		return message.Content
	}
	parts, reports := renderInstructionSources(sources, maxHintBytes, maxHintBytes, projectInstructionFrame, outer)
	if encodingErr != nil {
		return encodingErr
	}
	d.tracker.mu.Lock()
	for _, report := range reports {
		d.tracker.reports[report.Name] = report
	}
	d.tracker.mu.Unlock()
	if len(parts) == 0 {
		return fmt.Errorf("directory instruction delivery: no pending source fits the %d-byte envelope", maxHintBytes)
	}
	message, err := NewExternalContextMessage(ProjectContextName, strings.Join(parts, "\n\n"))
	if err != nil {
		return err
	}
	var names []string
	for _, report := range reports {
		if report.RenderedBytes > 0 {
			names = append(names, report.Name)
		}
	}
	// Stage outside history so tool calls and their results remain adjacent.
	call.Request.Messages = append(call.Request.Messages, message)
	d.active[call.Request] = directoryDelivery{scope: d.scope, message: message, names: names}
	return nil
}

func (h *directoryContextHook) AfterModelCall(ctx context.Context, arc *agentcore.AgentRunContext, call *agentcore.ModelCallContext) {
	if call == nil {
		return
	}
	d := h.ca.directoryHints
	d.mu.Lock()
	defer d.mu.Unlock()
	delivery, ok := d.active[call.Request]
	delete(d.active, call.Request)
	if !ok || ctx.Err() != nil || call.Err != nil || call.Response == nil ||
		arc == nil || arc.Agent != delivery.scope.core || d.currentScope() != delivery.scope {
		return
	}
	seen := false
	for _, message := range call.Request.Messages {
		seen = seen || sameExternalContext(message, delivery.message)
	}
	if !seen {
		return // A compaction retry may have rebuilt the request without the staged data.
	}
	arc.Agent.State().AddMessage(delivery.message)
	d.tracker.mu.Lock()
	for _, name := range delivery.names {
		info := d.tracker.reports[name]
		info.Delivery = "observed"
		d.tracker.reports[name] = info
	}
	d.tracker.mu.Unlock()
	for dir, source := range d.pending {
		for _, name := range delivery.names {
			if source.info.Name == name {
				d.observed[dir] = delivery.message
				delete(d.pending, dir)
			}
		}
	}
}

func (h *directoryContextHook) AfterAgentRun(_ context.Context, _ *agentcore.AgentRunContext, _ string, _ error) {
	d := h.ca.directoryHints
	d.mu.Lock()
	clear(d.active)
	d.mu.Unlock()
}

func (d *directoryContext) inspect() []InstructionSourceInspect {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.syncScope()
	d.tracker.mu.Lock()
	defer d.tracker.mu.Unlock()
	var reports []InstructionSourceInspect
	for _, report := range d.tracker.reports {
		reports = append(reports, report)
	}
	sort.Slice(reports, func(i, j int) bool { return reports[i].Name < reports[j].Name })
	return reports
}
