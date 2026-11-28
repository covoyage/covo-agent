# covo-agent

<p align="center">
  <img src="logo.png" alt="covo-agent" width="200">
</p>

[简体中文](README.zh-CN.md) | English

`covo-agent` is a general-purpose AI agent for the terminal, with general, code, and cyber modes. It supports everyday knowledge work, software development, recon/verification, automation, persistent context, and external-system collaboration through an interactive TUI, tools, memory, skills, safety controls, and extensible integrations.

![covo-agent terminal interface](screenshots/index_en.png)

## Highlights

- **Interactive terminal workflow**: streaming responses, tool activity, mouse selection, session history, model picker, themes, and shell completion.
- **Multiple execution modes**: interactive TUI, `-p/--print` for one-shot output, and `exec` for policy-controlled non-interactive runs.
- **Coding tools**: file search and editing, patch application, shell execution, code analysis, review, test generation, Git worktrees, and checkpoints.
- **Cyber mode**: autonomous recon, verification, and exploitation. The parent sets `scan_profile.allowed_hosts` to operator-authorized hostnames before active host/URL `scan` recipes run (`list`, nmap, subfinder, rustscan, ffuf, katana, nuclei, hydra, metasploit, msfvenom, responder, impacket, netexec, fscan, bloodhound, hashcat, john, pwntools, …). Known secondary targets are checked and arbitrary network `extra` flags are refused. Local native scanner launches respect active OS sandbox child-network denial; default/workspace profiles do not enforce destination allowlists at the OS level. Findings, assets, coverage, and HTTP replay evidence are recorded in the engagement ledger.
- **Limited native web checks**: if local `curl` is missing, its `scan` recipe can perform one scoped Go HTTP GET with no extra flags. `web_param_probe` sends one inert marker through an existing query parameter of a recorded GET request. Both produce evidence, not a vulnerability verdict or a replacement for full template and browser scanners.
- **Web evidence workflow**: `web_context` summarizes a recorded endpoint without raw headers or bodies. `csrf_retest` fetches a fresh token from a recorded GET and submits one same-origin form POST; it requires authorized host scope and approval for the POST, and never returns or stores the refreshed token. A successful submission is not a CSRF finding without a negative control.
- **Persistent context**: sessions, memory providers, skills, goals, snapshots, commitments, profiles, and project-level configuration.
- **Provider flexibility**: OpenAI, Anthropic, Gemini, Xiaomi, OpenRouter, and OpenAI-compatible custom providers.
- **Safety controls**: approval gates, allow/deny policies, secret redaction, URL/path checks, OS sandbox profiles, audit logs, and doom-loop recovery.
- **Extensible integrations**: MCP servers, ACP, LSP, plugins, extensions, communication gateways, and custom providers.

## Requirements

- Go **1.25.0** or newer for source builds.
- An API key or login for at least one supported model provider.
- Git is recommended for checkpoints, worktrees, review, and repository-aware features.
- Chrome or Chromium is optional and enables the full browser tool experience.

Feature availability can vary across macOS, Linux, and Windows. Run `covo-agent doctor` to inspect the current environment.

## Install

Install the latest release with a single command:

```bash
curl -fsSL https://raw.githubusercontent.com/covoyage/covo-agent/main/install.sh | bash
```

The script downloads the binary for your OS and architecture from the GitHub Releases page, installs it to `~/.covo-agent/bin`, and adds it to your `PATH`. Pass `--version <version>` to install a specific release, or `--no-modify-path` to skip the shell-config edit.

Install with Homebrew on macOS or Linux:

```bash
brew install --cask covoyage/tap/covo-agent
```

Install with Scoop on Windows:

```powershell
scoop bucket add covoyage https://github.com/covoyage/scoop-bucket
scoop install covoyage/covo-agent
```

Release archives and checksums are also published on the GitHub Releases page.

Install the latest version with Go:

```bash
go install github.com/covoyage/covo-agent/cmd/covo-agent@latest
```

The binary is installed to `GOBIN`, or to `$(go env GOPATH)/bin` when `GOBIN` is not set. Make sure that directory is on your `PATH`.

> Note: `go install ...@latest` and source builds resolve every dependency from the module proxy, so no local module setup is required. See [Build From Source](#build-from-source).

### Build From Source

Source builds use the dependency layout declared in `go.mod`; all dependencies are fetched from the module proxy automatically:

```bash
mkdir covoyage && cd covoyage
git clone https://github.com/covoyage/covo-agent.git
cd covo-agent

go build -o bin/covo-agent ./cmd/covo-agent
```

Optionally install the binary on your `PATH`:

```bash
install -m 0755 bin/covo-agent "$HOME/.local/bin/covo-agent"
```

To build against a local checkout of a dependency, use a Go workspace rather than a `replace` directive — a committed `replace` would break `go install ...@latest` and release builds, while a workspace stays local:

```bash
go work init .
go work use ../covonaut   # sibling checkout of a dependency
```

`go.work` is git-ignored. Use `GOWORK=off` to build against the published module versions. The currently selected published SDK lacks step-scoped tool registration identities: this build remains compilable but **refuses Agent initialization** with that dependency. Publish/select the coordinated SDK before a standalone release; there is no unprotected runtime fallback.

## Quick Start

Configure a provider and model:

```bash
covo-agent setup
# or reopen the model/provider picker later
covo-agent model
```

Credentials can also be managed explicitly:

```bash
covo-agent auth add OPENAI_API_KEY=your-key
covo-agent auth list
```

`covo-agent auth login github` uses the GitHub OAuth device flow. For `openai`, `anthropic`, and `gemini`, login opens the provider's API key page in your browser and stores the key you paste into the terminal (it is not an OAuth flow).

Start the interactive TUI in a project directory:

```bash
cd your-project
covo-agent
covo-agent "Find a failing test, fix it, and run the relevant tests."
covo-agent --continue
covo-agent --session
covo-agent init .
```

Run a single prompt without the TUI:

```bash
covo-agent -p "summarize the current repository"
covo-agent --print "review the uncommitted changes" --json
```

Run a constrained headless task:

```bash
covo-agent exec "find the cause of the failing tests" \
  --tools read,grep,glob,bash \
  --allow 'bash:go test *' \
  --deny 'bash:rm *' \
  --permission smart \
  --add-dir ../shared-lib \
  --output-format streaming-json
```

## Execution Modes

| Mode | Example | Use case |
| --- | --- | --- |
| Interactive TUI | `covo-agent` or `covo-agent "prompt"` | Iterative coding, tools, approvals, and session navigation |
| Resume | `covo-agent --continue` | Continue the latest session in this directory |
| Init | `covo-agent init .` | Create `AGENTS.md` project guidance |
| Print | `covo-agent -p "prompt"` | Scripts and a single terminal response |
| Print JSON | `covo-agent -p "prompt" --json` | Structured automation output |
| Exec | `covo-agent exec "prompt"` | Non-interactive agent runs with explicit policies |
| Cyber exec | `covo-agent exec --mode cyber "map hosts on example.com"` | Non-interactive recon run |
| Cyber cron | `covo-agent cron add recon '@daily' 'map hosts'` | Scheduled recon run |
| Exec JSON stream | `covo-agent exec "prompt" --output-format streaming-json` | NDJSON events for text, tools, and errors |
| Structured output | `covo-agent -p "prompt" --output-schema schema.json` | Final answer must match a JSON Schema |

Useful root flags include:

```text
--provider <name>          Override the configured provider
--model <name>             Override the configured model
-c, --continue             Resume the latest session in this directory
--session                  Open the session picker on startup
--mode general|code|cyber  Select the agent mode
--session-id <id>          Resume or create a named session
--sandbox <profile>        workspace, read-only, strict, devbox, off, or custom
--system-prompt <text>     Replace the default system prompt
--output-format            text, json, or streaming-json
--output-schema            JSON Schema for the final answer
--append-system-prompt     Append text to the default system prompt
--permission               TUI: ask|auto|full; exec: smart|full|off
--add-dir <path>           Extra workspace directory (repeatable, max 16)
--yolo                     Bypass approval prompts (high risk)
-p, --print                Run one prompt and print the result (no TUI)
```

Use `covo-agent --help` for the complete and current flag list.

Pending steering (for example `/steer` or an interactive subagent completion notification) interrupts `sessions_wait` in either mailbox or targeted mode without cancelling the current run or its children. Steering is checked before waiting and every 200 ms while waiting; the queued message is delivered before the next model request. Passive context and queued follow-ups do not interrupt waits.

Interactive child-completion wakes are generation-scoped. Results are saved to the parent session captured at spawn **before** notifying the UI. Stop invalidates automatic work even during prompt/model preparation; old children can finish and save results but cannot restart or steer a later user task. After stop or a configuration change, an accepted explicit prompt (including an explicitly queued user prompt) re-enables eligible automatic work in a fresh scope. Plan mode suppresses new automatic wakes and newly submitted completion steering; it does not retract context already delivered before the phase change. Switching back to Act alone does not replay the backlog. Agent/session/phase changes, rewind preparation and UI shutdown invalidate stale reservations.

Automatic turns serialize admission with ordinary submissions and revalidate after preparation and immediately before model dispatch. They peek only messages in the admitted wake scope, without draining unrelated/older messages. Acknowledgement follows successful model consumption and verification that the inbox context is in persisted session history. Deliveries rejected/cancelled before consumption, failed model calls and unpersisted contexts remain pending; stopping later does not undo an already persisted delivery. Automatic handling failures pause further automatic retries until explicit input. Persistence failure never becomes an automatic wake. Active-run completion steering retains its durable inbox fallback, so delivery is **at least once**, not exactly once; a later explicit request may see a result that was already steered.

Wake control state is local to the running UI, not restored across process restarts. Saved results remain available, but a new UI does not automatically adopt old scopes. Same-session agent replacement preserves session identity and explicit queued prompts; late children can still save to their original inbox after the old agent closes.

New normal/automatic inbox deliveries and interactive child-completion steering are lower-trust **user-role data**, named `covo_inbox` and `covo_subagent_result`, not system instructions or new human requests. Source fields and body text are JSON-escaped inside a host-owned envelope, even for short or apparently prewrapped input. Fixed system guidance is supplied separately; external text is never interpolated into that guidance. Labels provide provenance, not permission or proof of authenticity. Existing Stop/Plan, scope, approval and schema-review gates remain authoritative, and completed-child claims still need verification.

Automatic receipts require the expected user role, source name, scope/message identity and exact envelope in persisted history. Those names survive session resume, even where generic metadata is not retained. External steering is excluded from human-prompt trajectory entries; genuine human steering and user text quoting the same envelope are unchanged. Existing explicit inbox-drain semantics and at-least-once delivery remain unchanged.

This is a delivery-role boundary, **not** a prompt-injection sandbox or a guarantee about model behavior. It does not rewrite user/project instructions, tool-result roles, compaction summaries or arbitrary trusted-plugin mutations. Old system-role inbox records lack reliable provenance and are **not heuristically migrated**; they retain their prior roles. Start a fresh session if the old high-priority context should not be reused.

MCP tool-list notifications refresh the catalog before subsequent discovery or calls, including within the same agent run. Listings follow pagination and publish only stable snapshots; each successful refresh advances the connection's catalog revision and requires renewed schema review for bridged calls. Failed refreshes retain the previous snapshot but report an error, with a 5-second automatic retry cooldown; use the MCP tool's `refresh` action to retry explicitly. Existing sandbox and approval checks remain in place.

Matching agent catalogs reuse immutable search/schema preparation through a bounded weak-reference index. Connection identity, catalog revision, permissions, output budgets and schema-review state remain independent. Completed agents' schemas are not kept alive by that index; measured scope and reproduction commands are documented in [the tool catalog](docs/tool-catalog.md).

### Hosted configuration sources

ACP, `gateway start` and `mcp serve` load project settings through a data-only policy **before merging or registering providers/starting MCP**. Global/profile configuration remains host-owned. Project overrides may select `provider`, `model`, `mode`, `scoped_models`, `model_config`, `display` and `tools`; all other top-level sections are ignored with source-path/field diagnostics, including MCP, environment, skills, provider definitions, auxiliary endpoints, approvals, filesystem scope, execution/context policy, Computer Use and custom modes. Whole sections are filtered, so a project cannot inject environment/arguments into a trusted same-name server.

Local interactive terminal project overrides remain supported. Non-interactive runs (`exec`, `-p`/`--print`, `review`) default to the same data-only project policy unless the directory is trusted via `--trust` (persisted in `~/.covo-agent/project-trust.json`); projects explicitly marked `untrusted` refuse `--trust`. Project files are sparse overrides: omitted provider/model/mode fields no longer introduce another set of defaults. Malformed project YAML is reported rather than silently replaced with defaults. `Config.ConfigSources()` and `IgnoredProjectFields()` return detached accounting without configuration contents. Hosted reloads retain their original project directory/profile/policy, including skill configuration callbacks; ACP uses the client's cwd, not the server's cwd. Skill setting updates load/save the original stored profile source, not the merged project overlay, and update live settings only after successful persistence.

Exec policy files (`policy.yaml` / `.covo-agent-policy.yaml`) accept optional `canonical_matching: true` to apply Unicode NFC + case-folding matching across command rules and `prompt_user` prefixes while preserving exact-match defaults. Image loading (`read_image`, `view_image`) unconditionally enforces decoded dimension/pixel bounds (`16384` per side, `40M` pixels) and supports the opt-in `safe-image-decoder` feature flag to re-encode images without EXIF/text metadata and normalize JPEG orientation. In the interactive TUI, unused clipboard-pasted temporary PNGs are removed on submit/exit (user-owned files are untouched), and an Esc press right after steering absorbs accidental interrupts once before cancelling. SQLite session listings use deterministic `(updated_at DESC, id DESC)` ordering, targeted indexes, and trigger-maintained `message_count`. Background `process wait` honors turn/context cancellation promptly, and `process poll` surfaces `draining: true` while exited pipes finish draining.

This is a configuration-source boundary, not a sandbox or authentication of arbitrary filesystem contents. Global/profile paths and directly supplied embedding configuration remain the host's responsibility; existing Hook, skill, tool, approval and workspace policies remain separate.

### Controlled MCP direct visibility

Each trusted MCP server configuration may opt in with `always_direct_tools: [exact_tool_name]` (server-local names, no wildcards; empty by default). Before each model step the application refreshes the catalog and reconciles owned direct bindings. At most **8 tools and 16,000 UTF-8 bytes of complete JSON definitions** are exposed; oversized, missing, conflicting or unavailable selections are diagnosed and remain on the existing discovery path. Schemas are never truncated. Lean mode may retain these bindings, but active toolsets, role/name filters, Plan and transport availability still apply.

Only the complete definition actually sent in the current model step counts as schema review. Calls delegate through the existing MCP transport with the same captured connection/catalog revision and schema fingerprint, including post-approval revalidation and native evidence; direct visibility grants no execution permission. `mcp list` counts and labels active `always_direct_tools` alongside deferred tools (`direct_count`, `direct_tools`, `direct: true`) and tool annotations. A removed/changed catalog or local registration rejects stale calls; subsequent steps receive reconciled bindings. Host calls without a model-step schema must use the ordinary discovery/bridge path.

MCP Streamable HTTP clients treat `HTTP 404` on an established session (including notification streams and elicitation reply POSTs) as session expiry: in-flight calls fail promptly without automatic replay, the next operation performs a fresh handshake within the caller's deadline, and abandoned or closed sessions send a single `HTTP DELETE` with `Mcp-Session-Id`. Standard MCP tool `annotations` (`readOnlyHint`, `destructiveHint`, `idempotentHint`, `openWorldHint`, `title`) are preserved in discovery/audit metadata; `readOnlyHint: true` takes precedence over `destructiveHint`/`openWorldHint` only in automatic (`smart`) approval mode when no explicit `MCPTool(...)` ask/deny rule or Plan-mode restriction applies.

### Step-scoped local tool registrations

Each model step captures the full local registry's registration identities and detached schema/hook/concurrency metadata before tool selection and model-preparation hooks. Replacing, removing or re-registering a name invalidates pending calls even when the schema or Tool pointer is identical. Identity is rechecked after approvals/middleware and at final dispatch admission; stale calls return real errors for the model to reconsider next step, never automatically retrying side effects. Calls already admitted finish on their captured implementation and after-hooks. New registrations become callable on the next step.

Scheduling, `tool_search`/`tool_describe`, the local `tool_call` bridge and Code Mode use the owning step's view. Lean selection is still visibility, not a new invocation whitelist; hidden registered tools retain their existing discovery, schema-review, Plan and approval requirements. Nested invocations inherit the step. Standalone host invocations capture a fresh scope at entry; retained contexts from closed/rejected/cancelled steps cannot refresh themselves. Provider retries retain the original step; the next model step captures a fresh registry. MCP connection/catalog revisions remain separate and unchanged.

Configure Tool objects and wrappers before running; runtime changes must use `RegisterTools`/`UnregisterTools`, not mutate borrowed Tool pointers in place. This binding does not freeze closure-owned state, intercept trusted code calling Func directly, or provide an OS sandbox. The application requires SDK identity support before initializing an Agent; the unchanged published v1.1.7 dependency therefore builds but explicitly refuses execution until the coordinated SDK is published and selected.

### Instruction-context byte budgets

Automatic startup project instructions retain nearest-file precedence and the existing five-ancestor walk. The project section is capped at **16,000 rendered UTF-8 bytes**, each file at **8,000**, and `~/.covo-agent/SOUL.md` independently at **8,000**. Memory keeps the section-aware helper's skeleton-first behavior, with an additional **12,000-byte hard output cap only in PromptBuilder**. Explicit `--system-prompt` / `--append-system-prompt`, standing orders, stable/volatile guidance and separators between independent sources are outside these caps; this is not a total system-prompt limit. Source framing, escaping, internal separators and truncation notices count. Invalid UTF-8 files are skipped with diagnostics; threat scanning precedes truncation.

Local file tools and local terminal path hints discover supported subdirectory guidance on first access, with deterministic ordering and physical workspace confinement. Read-only calls may finish; affected side-effecting calls are refused until a successful model request has received the staged guidance, then must be retried through all ordinary gates. Each delivery is named user-role DATA (`covo_project_context`), capped at **8,000 bytes including the complete JSON envelope**; shared fixed host policy is separate. Omitted sources remain pending for later deliveries. Direct/nested tool invocation cannot bypass this gate. Data is staged after complete tool results, never between an assistant tool call and its results; failed/cancelled or rebuilt-away model requests retain pending guidance. It neither creates a human task nor establishes file-write version baselines.

Implicit directory reads respect read safety and deny/ask policies, do not request approval themselves, and do not read local substitutes for ACP/editor, remote or MCP operations. Unavailable/invalid/blocked sources are reported rather than granting permissions or stopping unrelated authorized work. Directory discovery is runtime/session/backend scoped, not a file watcher or shell-path parser; terminal argument extraction is heuristic. Active `covo_project_context` entries (the latest ACP host brief and up to 16,000 bytes of observed subdirectory guidance) survive full compaction without duplication, and dropped entries are re-staged if accessed again. Workspace and ecosystem skill discovery/reads enforce current read path policies, symlink root containment, `extraWorkspaceRoots`, and `workspaceOnly` (`$HOME` personal skill ecosystems are skipped when `workspaceOnly` is enabled). Inline `data:` image token estimates read header dimensions (`PNG`/`JPEG`/`GIF`/`WebP`) without full pixel decoding or base64 character-length inflation. `/context` reports detached source byte counts, truncations, omissions and runtime delivery state; startup inspection is a prospective rebuild, not proof of what the last model request contained.

### Bounded tool output

`run_code` captures at most **100 KiB each** of stdout and ordinary diagnostic stderr. Background `process` output retains at most **200,000 bytes per process**, shared by stdout/stderr. Capture keeps a fixed prefix and rolling suffix, continues draining after its limit, and inserts an omission notice without splitting valid UTF-8 code points. These are capture limits, not memory sandboxes for the executed program, host tools, or the number of simultaneous processes.

Results expose `output_bytes`, `retained_bytes`, `omitted_bytes`, `truncated`, `output_complete`, and `output_drain_timed_out`; `run_code` also reports per-stream byte totals. Counts refer to original output bytes, excluding omission notices and display normalization; leading/trailing whitespace may still be trimmed by `run_code`. Process poll/wait previews have smaller display budgets (1,000/2,000 bytes); list previews use 200 bytes. Their omitted counts include display omissions. `process log` paginates a bounded retained view, so offsets and `total_lines` refer to that view (including the omission notice), not the full original output.

Process exit and pipe completion are separate: after the direct child exits, capture waits at most **2 seconds** for inherited pipes, then closes its readers and reports incomplete capture without changing the child's exit code. An exited process can temporarily have `output_complete=false` while draining. `output_complete=true` means capture reached the stream end, not that no bytes were omitted. Draining timeout does not terminate intentionally surviving descendants; manage their lifecycle separately.

Code Mode stderr also carries newline-delimited tool requests. Plain diagnostic lines can exceed the capture budget and are still drained. JSON/IPC frames larger than 100 KiB are rejected explicitly; tool responses are limited to just under 1 MiB to fit the generated SDK scanner. Accepted nested tool calls remain sequential and obey the existing call-count/approval limits. Protocol read/write failures are surfaced, and returned capture metadata is preserved on execution errors. Host callbacks must honor context cancellation: the owned pump stops waiting after cancellation, but cannot forcibly stop a context-unaware Go callback. This is not a streaming serialization limit on arbitrary host-tool result objects.

## Command Map

| Area | Commands |
| --- | --- |
| Setup and health | `setup`, `model`, `config`, `auth`, `doctor`, `status`, `version`, `update` |
| Sessions and knowledge | `session`, `memory`, `skill`, `dreaming`, `commitments`, `backup`, `restore`, `migrate` |
| Coding workflow | `analyze`, `review`, `pr`, `testgen`, `worktree` |
| Integrations | `mcp`, `acp`, `lsp`, `gateway`, `pairing`, `plugin`, `ext`, `package` |
| Personalization | `profile`, `language`, `theme`, `features`, `template` |
| Automation | `exec`, `cron`, `heartbeat`, `completion` |

Every command has its own help page:

```bash
covo-agent session --help
covo-agent gateway --help
covo-agent mcp --help
```

Shell completion is available for Bash, Zsh, Fish, and PowerShell:

```bash
covo-agent completion zsh > "${fpath[1]}/_covo-agent"
covo-agent completion bash > ~/.local/share/bash-completion/completions/covo-agent
```

## Configuration

The default global configuration is stored in:

```text
~/.covo-agent/config.yaml
```

A project can override global values with `.covo-agent.yaml`. The loader searches upward from the current directory and stops at the Git root or the user home directory.

Minimal configuration:

```yaml
provider: openai
model: gpt-5.6
mode: code
```

Environment variables in YAML are expanded, so secrets can remain outside the config file:

```yaml
custom_providers:
  - name: Local
    protocol: openai/chat
    base_url: ${CUSTOM_BASE_URL}
    api_key_env: CUSTOM_API_KEY
```

Credentials managed by `covo-agent auth` are stored in `~/.covo-agent/.env` with restrictive file permissions. Project and process environment variables may override configured values.

Profiles use isolated data directories under:

```text
~/.covo-agent/profiles/<profile>/
```

Set `COVO_PROFILE` or use the `profile` command to select one.

Set `COVO_USER_AGENT` to override the `User-Agent` header sent to LLM providers (defaults to `covo-agent/<version>`).

Terminal diffs and code blocks are syntax-highlighted by default: diff-semantic line coloring plus token-level highlighting (language inferred from the file extension), following the active theme. It covers approval diffs, post-edit diff previews, written-content previews, and code fences in assistant messages. Set `COVO_SYNTAX_HIGHLIGHT=false` to disable globally.

## Data Locations

| Path | Purpose |
| --- | --- |
| `~/.covo-agent/config.yaml` | Global configuration |
| `~/.covo-agent/.env` | Provider credentials and environment values |
| `.covo-agent.yaml` | Project-level overrides |
| `~/.covo-agent/sessions/` | Persistent sessions and lifecycle sidecars |
| `~/.covo-agent/skills/` | Installed and user-created skills |
| `~/.covo-agent/covo-agent.log` | Async diagnostic log; daily/8 MiB rotation, 64 MiB total managed-file cap, at most 7 days by default |
| `~/.covo-agent/profiles/` | Isolated profile data |

Session SQLite writes acquire the writer lock before allocating message sequence numbers. Connections use a 5-second busy timeout; writer admission gets at most two additional attempts with 100/200 ms backoff. Transaction bodies and failed commits are never automatically replayed. A commit error reports an unknown write outcome: inspect persisted state before retrying a non-idempotent operation. Foreign-key enforcement is reapplied on every connection, including after reconnects.

The canonical session database carries SQLite `application_id=0x434f564f` (`COVO`) and exactly one `schema_version` row (format **1**). Existing files are checked read-only before journal configuration, then rechecked under the migration writer lock. Foreign identities, unsupported or malformed version markers, and unrecognized layouts fail explicitly with `ErrSessionCompatibility`; there is no reset, downgrade, empty/memory fallback or automatic read-only recovery. Recognized unversioned session layouts are upgraded additively, retaining extension columns/tables and message data. Safe column repair, small legacy FTS rebuilds, and the final identity/version stamp commit together; large legacy FTS indexes keep their existing bounded-startup LIKE fallback.

Session Store writes recheck identity/version inside their writer transaction, including snapshot replacement and prompt queues, so a marked upgrade by another instance stops subsequent writes. Breaking format changes must bump the format version and define explicit migration support rather than relabel unknown data. This gate covers the session Store, not rollout/other databases, arbitrary raw `DB()` callers or older binaries that ignore these markers; it does not hot-revalidate every read or authenticate an unmarked database with an identical legacy layout. It cannot provide a filesystem CAS against external file replacement. Back up session files before changing builds; use a compatible build or restore a compatible backup when admission is refused.

## Safety

Tool actions that can mutate files, execute commands, or affect external systems pass through approval and policy layers. For automation, use explicit allow and deny rules and a sandbox profile. The `--allow`/`--deny` patterns only apply to `exec` runs; interactive sessions use the approval gate instead.

```bash
covo-agent exec "run the test suite and fix one failure" \
  --sandbox workspace \
  --allow 'edit:*' \
  --allow 'bash:go test *' \
  --deny 'bash:git push*'
```

`--yolo` bypasses ordinary dangerous-operation prompts, not hard denies or configured fresh-human checkpoints. Use it only in an environment where unrestricted ordinary tool execution is acceptable.

### Fresh one-time human checkpoints

Enable the existing **`exec-policy` experimental feature** (off by default), then add literal command prefixes to the selected `policy.yaml` or `.covo-agent-policy.yaml`:

```yaml
prompt_user:
  - "git push"
  - "npm publish"
```

The normal policy search order is unchanged: home directory before workspace, first matching policy file rather than merged files. `prompt_user` compares the trimmed submitted command string with a literal prefix, including suffixes containing paths or shell separators. It is **not a glob or shell parser**; empty prefixes, glob syntax and multiline prefixes fail policy loading. Prefixes can conservatively match longer command names. Existing command/tool/path denies win; matching checkpoints win over ordinary allows, YOLO, approval mode `off`, saved/session/category grants, smart review and Hook allowances.

This batch covers agent-managed `bash` and `process(action="spawn")`, including nested `InvokeTool` calls. It does not interpret shell aliases, wrapper commands, process stdin, arbitrary code inside other tools, remote commands or manually entered terminal/shell escapes. Configure the relevant submitted prefixes; this is **application policy, not an OS sandbox or a tamper-resistant administrator policy**. Protect policy files and feature configuration separately.

The native TUI shows the escaped, secret-redacted command and original-argument SHA-256, with a unique request ID. Its dedicated picker offers only **accept this call once / decline / cancel**, defaults to decline, and never saves a grant. Text `yes`, ordinary approval callbacks and model questions/answers cannot satisfy it. Responses are bound to the exact pending request and argument bytes; cancellation, session/phase round trips, core/agent replacement and stale callbacks invalidate confirmation.

Headless, ACP, gateway ordinary-approval bridges and spawned children do not receive this human capability in this batch: matching commands fail closed even with their usual auto-approval settings. Children do not inherit the parent's TUI requester. Embedding hosts have a separate `SetHumanCheckpointRequester` API; only bind it to a genuinely human, request-bound frontend. No checkpoint rules are enabled automatically.

### File-content version baselines

The application's structured local file tools validate a per-agent byte-version baseline, not just a remembered path. A compatible SDK text read pins its backend and records the **actual original bytes used by the read**, before line selection/truncation. Windowed/truncated reads may establish the file version but do **not** prove that the model saw the entire file. Failed reads, directory listings and media/binary dispatch do not establish text baselines. There is no after-hook reread that silently substitutes newer bytes.

Existing-file writes/edits, append, move and delete, plus `apply_patch`, revalidate fingerprints under the common in-process path locks **after approval**. New-file creation remains allowed without an earlier read. Relative and symbolic aliases resolve consistently for content edits; move/delete refuse symbolic-link paths and non-regular files. Successful known writes advance that agent's baseline; moves/deletes update the known destinations/absence. Failed/unknown mutations invalidate affected baselines. Another agent's observations never grant access, and backend changes clear the old observations. Formatting or other later changes may require another read.

Versioned structured mutations are deliberately **local-regular-file only**. ACP/editor and remote backends may still serve reads, but these application mutation paths explicitly reject them instead of writing to disk as a fallback. The existing editor protocol has no compare-and-swap revision contract. This is not an OS sandbox, an external-process CAS, or protection against arbitrary trusted plugins, shell scripts, hard-link aliases, backend startup/IO that ignores cancellation, or another process modifying paths between validation and mutation. Existing approval/path/sandbox checks remain separate requirements. Baselines are runtime-scoped and must be re-established after agent replacement/restart.

Patches simulate dependent operations in order without granting observations, and start committing only after preflight succeeds. The first commit failure/cancellation stops successors. Reports retain `status`, `phase`, `files_modified`, `files_created`, `files_deleted` and ordered `outcomes` with `completed`, `failed`, `unknown` or `skipped`. A started failing mutation is conservatively `unknown`; completed effects are not rolled back, and created parent directories may remain. Move reports both its source deletion and destination creation. Re-read uncertain paths before retrying.

The coordinated SDK `FailureResultCarrier` keeps explicitly marked structured failure payloads alongside real tool errors, including partial-cancellation reports in model history; ordinary errors keep their previous behavior. Successful text-byte observation requires the patched SDK read interfaces. Published covonaut v1.1.7 lacks these interfaces and registration identity protection; the application now refuses Agent initialization with it. Standalone SDK/tool embeddings without this application gate must not treat legacy reads as version observations. Publish/select the patched SDK before releasing the complete workflow.

### Ordinary compaction publication

Automatic, manual and overflow-triggered application compaction now prepare detached history. Summary errors, nil/empty/unrecognized summaries, cancellation and lack of measurable progress fail without substituting an error notice for discarded conversation. Engine counters/state are published only after acceptance. A history revision change (including replace/restore ABA), session change or agent replacement rejects the candidate instead of guessing how to merge newly accepted work.

For an owned session, the complete rich-message snapshot is atomically replaced in SQLite before publishing memory; failed storage preserves the previous live history and rolls back database changes. An uncertain commit remains an explicit unknown outcome: reconcile durable state before retrying. Successful persistence is the commit point, so cancellation afterwards does not leave memory behind the committed snapshot. Ordinary append saves remain unchanged. Explicitly selected truncate engines still perform intentional truncation; this does not change independent memory flush/image-asset policies or turn those side effects into a distributed transaction. Custom context engines must support the prepared-publication API rather than silently bypassing it.

### Model and mode transitions

State-preserving TUI/ACP replacements are prepared privately before publication. Active runs and queued core work reject switching; TUI Stop can cancel preparation. A model/provider/context-window change (or mode change with new prompt/tools) estimates the candidate's converted messages and selected schemas, reserving **at least 25%** of the target window for output/safety; an explicit larger output limit reserves more. Unknown capacity retains the existing **128,000-token configuration fallback**, with a warning. Estimates use the framework heuristic, not a provider-specific tokenizer or a guarantee about network-side tokenization.

If needed, a private compressor uses the **old model**, or its configured auxiliary compression route. Up to three strict shrinking passes are allowed. Summary generation/parsing errors, empty summaries, cancellation, no progress, or remaining overflow reject the candidate without replacing the old in-memory history. A summary overflow does not recursively compact the live old conversation. Both this transition path and the application's ordinary prepared-compaction path reject lossy error-placeholder fallback. Named external data and synthetic boundaries are not selected as the latest human task. Only the exactly recognized application-generated system-prompt baseline is rebased, preserving any appended notes; arbitrary historical system messages are not guessed or rewritten.

Prepared host tool registrations are included in preflight; arbitrary model-preparation hooks are not executed speculatively. A live switched instance rechecks the final selected-model request at the provider boundary, after hooks and recovery rewrites, and rejects an over-budget request rather than dispatching it. Later user input or dynamic tools may therefore require explicit compaction or a larger model. Separate auxiliary calls retain their own budgets.

For an owned session, the validated history is committed through a dedicated **atomic snapshot replacement before publication**, leaving ordinary append saves unchanged. Its nullable rich-message payload column preserves message IDs, types, names, blocks and metadata across reopen; old rows remain readable. Write failure rolls back the replacement. An uncertain commit is reported explicitly, without automatic replay: reconcile persisted history before retrying; the old live instance alone cannot establish what committed on disk. A successful snapshot commit is the transition's commit point; a later cancellation does not undo it. This is not a distributed transaction with CLI configuration or ACP metadata files.

ACP retains its permission requester/editor filesystem across replacement and no longer publishes changed model/mode metadata or success when rebuilding fails. Context-aware ACP hosts propagate server cancellation through `ContextRebuildable`. Direct in-place `CovoAgent.Rebuild` calls that change model/provider now fail explicitly; embedding hosts should use `AgentRuntime.ReplaceContext`. The supported transition path requires the coordinated local covonaut SDK request-preview/strict-compaction APIs. The application now refuses Agent initialization with the unchanged published v1.1.7 (`GOWORK=off`), because registration identity protection is mandatory; publish/select the patched SDK before release.

### Platform-independent ACP integration

`covo-agent acp` is the platform-independent Agent entry point. Configure a
provider/model with normal covo setup, then configure your ACP client to launch:

```bash
covo-agent acp
# Optional isolated state and additional host-owned Skills:
covo-agent acp --state-dir /private/path/covo-acp --skills-dir /path/to/skills
```

The client communicates using newline-delimited JSON-RPC over stdio and supplies
an absolute workspace `cwd` through `session/new`, `session/load` or
`session/resume`. Standard operation needs no platform API token, platform
identity or private session metadata. The client owns process launch, workspace
preparation, task scheduling and platform-specific completion/review workflows;
covo owns model/tool execution and session state.

Interoperability requires compatible ACP versions/capabilities **and a client
that allows configuring an ACP Agent executable**. Implementing ACP does not add
covo to a platform's hardcoded runtime picker. No platform-specific registration,
polling or callback service is bundled; covo does not impersonate another Agent.

`covo-agent acp` uses standard ACP session, prompt, permission and MCP messages.
Model text/thinking and tool progress are streamed live. Text already sent from
a failed/rejected attempt is not retracted; the terminal error/cancellation
remains explicit, and rejected attempts do not become accepted conversation
history. No private reset/retraction extension is required.
`session/load` replays public conversation/tool history before replying;
`session/resume` restores without replay. Internal system/task DATA is not replayed.
Standard `configOptions` / `session/set_config_option` are supported alongside
legacy model/mode methods. The `effort` selector appears only for supported
model/provider controls; its selected value survives model/mode replacement
when supported, forks and restarts. OpenAI-compatible requests carry the real
reasoning control rather than only changing UI metadata.

`session/fork` copies persisted rich history into an independent session without
executing tools or the model. Source directory/approval grants and private host
context are not inherited. `session/close` cancels/joins active work, saves history
and releases the session; it remains resumable. `session/delete` removes history
and metadata, never workspace files. Failures are explicit; interrupted or
uncertain persistence must be reconciled rather than replayed.

Standard `additionalDirectories` on new/load/resume/fork grants extra workspace
roots through existing path checks (absolute existing directories, at most 16;
filesystem/home roots and duplicates are rejected). Reconnecting replaces the
previous client grants; omitted directories reset them. Ordinary permissions,
hard denies and fresh-human checkpoints still apply.

Images and embedded resources retain typed content through execution, persistence
and replay instead of becoming attachment placeholders. Resource links remain
references and do not silently read local files or bypass tool permissions.
Malformed or unsupported input is rejected explicitly; audio is not advertised.
The chosen provider/model must support the supplied content.
Incremental history saves preserve rich payloads while retaining append semantics;
ACP close/reconnect uses an atomic full snapshot replacement to avoid appending
the same history again. Text and image resource blobs are supported; unsupported
binary MIME types (including PDF) fail explicitly.
Text `annotations.audience` is applied as well as preserved for replay:
user-only text stays out of model requests and compaction, while assistant-only
text supplies model context without becoming the human task or title input.
Display-only prompts with no model-visible content are rejected explicitly.
Recorded tool outcomes survive restart/fork; failed or cancelled tools replay as
failed, not successful. Older rows without an outcome retain their legacy replay
behavior because the actual result cannot be reconstructed reliably.
Session index read/parse failures return a JSON-RPC error, not an empty or
active-session-only list.

ACP accepts qualified `provider:model` identifiers and preserves history through
cross-provider replacement. `covo-agent acp --list-models` prints the configured
catalog without creating a session. Session state uses `--state-dir` or
`COVO_ACP_STATE_DIR`, independently of the selected CLI profile and HOME.

ACP clients can supply ephemeral host options through `_meta.covo` on session
creation and resume (`model`, `mode`, `systemPrompt`); this optional extension is
not a requirement for ordinary clients. Standard `mcpServers` supports stdio and
HTTP; legacy SSE is not advertised. Duplicate/global MCP names
and failed host connections are explicit errors. MCP environment/header values
stay in memory, not metadata files. Runtime briefs are delivered as named
`covo_project_context` task DATA, independently of project instruction caps;
briefs over **16,000 decoded UTF-8 bytes** are rejected, never truncated.

Execution errors are JSON-RPC errors, cancellation returns `cancelled`, and
missing sessions never silently become fresh sessions. Model-call usage includes
observed failed/rejected attempts and is attributed by model; it does not claim
provider-reported actual USD cost. Prompt usage follows ACP's draft end-turn shape; optional
metadata retains model/cache detail. Standard `usage_update` reports estimated
current request input (including selected tool schemas) as `used`, and the
configured context window as `size`; it is separate from billed token totals.
An optional estimate marker is included, unknown windows omit the update,
and estimation failures are logged. Message/thinking `messageId` values survive
restart/fork. Settled tool output includes standard text/image `content` and
absolute file/workdir `locations`, also used in permission previews; presentation
does not read files or grant access. Confirmed local text mutations emit complete
standard `diff` content from mutation-owned before/after bytes, preserving BOM,
line endings, null preimages for creation, and empty deletion text. These snapshots
persist for identical restart/fork replay without entering model context or expanding
normal tool text/offload. Binary or unknown final effects are omitted with warnings
or explicit failure reports; partial patches show only known committed effects.
ACP permission requests also include standard proposed `diff` content for these
local mutations. Path/tool policy checks run first, followed by read-only versioned
planning, one client approval, an independent recheck of all planned byte versions,
and only then the actual mutation (including parent directory creation). Preview
uses the same retained bytes/plan as execution; it performs no extra presentation
reads. Denial/dismissal/cancellation writes nothing; changes while awaiting approval
fail explicitly, including newly appearing files or a newer observation baseline.
Invalid plans fail before asking. Proposed snapshots do not enter history/model
context; only confirmed results persist. Binary paths retain ordinary approval
without fake text diffs. Legacy TUI/headless approval timing remains unchanged;
version-protected mutations remain local regular files only.
Only single-use approval is offered; ordinary ACP
approval does not bypass covo permission rules or fresh-human checkpoints.
Queued turns retain their own request contexts: cancellation reaches active
model/tool execution, and cancelled queued work is skipped before execution.

The command catalog advertises only `/compact [focus]`, which uses the existing
atomic compaction snapshot path without echoing or executing another task.
Insufficient history reports an explicit no-progress error without replacing it.
Commands accept human task text only: attachments and additional assistant-only
context are rejected rather than silently discarded. Unknown slash names remain
ordinary prompts; TUI and approval commands are not exposed.

Clients declaring `clientCapabilities.session.compaction: {}` receive negotiated
`compaction_update` notifications with stable operation IDs. Every started
compaction reaches `completed`, `failed`, or `cancelled`, including successful
no-ops; terminal summaries are text blocks or `null`. Other clients receive
standard `session_info_update` with optional `io.covoyage/compaction` metadata.
Successful generated summaries retain their ID and public summary in the atomic
snapshot and replay on load, including after restart/fork. Failed/cancelled
operations and no-ops without a generated summary are not invented as replay
records, and internal summary scaffolding/acknowledgements are not shown.
Summary streaming is not advertised; detached model-switch preparation does not
emit this compaction lifecycle.

Clients explicitly declaring `clientCapabilities.elicitation.form: {}` receive
session/tool-bound `elicitation/create` requests for `ask_user` and `clarify`.
Forms preserve option descriptions, defaults and native multi-selection; a
separate optional custom-answer field permits free text alongside suggestions.
Answers are validated without coercion. Missing/null form support, decline,
dismissal and an empty accepted answer retain the tools' declared-default
behavior (or fail without a default). Malformed answers, transport errors and
Prompt cancellation never become defaults. An explicit `ask_user` question
timeout can still use its default while the parent Prompt remains active.
Credential-like questions are conservatively rejected, not sent as forms or
silently defaulted. Form callbacks survive
model/mode/effort replacement and do not grant tool permissions or satisfy
fresh-human checkpoints.

Clients explicitly declaring `clientCapabilities.elicitation.url: {}` or
`clientCapabilities.elicitation.form: {}` can handle MCP 2025-11-25 server-originated
`elicitation/create` requests (both `url` and `form` modes) and URL-required errors
(`-32042`). Outbound `tools/call` requests attach an opaque `_meta["io.covoyage/callId"]`
correlation token so server requests (including over stdio or GET streams) associate
with their exact originating call when echoed; HTTP POST SSE requests remain bound to
their originating POST, and unassociated or ambiguous requests are rejected explicitly.
GET/POST streams can deliver `notifications/elicitation/complete`. MCP advertises
standard form and URL elicitation capabilities at initialization, while a missing or
unnegotiated interactive host fails explicitly (never silently defaulting or falling
back to form mode for secrets). Other MCP protocol versions are not enabled.
MCP server cancellation targets its original reverse-request ID, without
cancelling an unrelated client request with the same numeric ID.

`accept` means consent to navigation, **not authorization completion**. Only a
completion notification from the original configured MCP connection produces
ACP `elicitation/complete`, using its original opaque ACP ID; unknown/duplicate
IDs are ignored. Original tool calls are never automatically retried. The trusted
MCP service must verify that the initiating and completing authenticated users
match and provide a public, non-preauthenticated workflow URL without credentials
or personal data. Covo checks common unsafe URL forms, requires HTTPS except
loopback development, and neither opens/prefetches pages nor obtains credentials.
Clients must show the full URL and open it only after consent in a secure context
inaccessible to language models. URL answer content is rejected; rejected/dismissed
content is ignored. URLs and completion handles remain transient, including in
URL-required error evidence (only byte count/hash are retained). Cancellation,
connection closure and runtime replacement cannot produce false completion;
outstanding interactions are bounded to 64 per connection.

The patched SDK is required for these ACP capabilities. The unchanged published
SDK is intentionally refused; publish/select the coordinated SDK before release.

The local end-to-end test uses an independent standard JSON-RPC client, a mock
LLM API and the real covo binary, with no platform imports or private metadata:

```bash
COVO_TEST_ACP_BINARY=/absolute/path/to/covo-agent \
  go test ./internal/acp -run '^TestStandardACP.*ActualProcess$' -count=1 -v
```

### Provider failures and bounded output recovery

Native HTTP providers retain structured status, error code/type and Retry-After metadata. The shared SDK decision drives both model retry/failover and application recovery: confirmed quota/billing exhaustion is terminal, with no automatic account rotation or fallback; ordinary rate limits remain transient. Transport recovery allows at most **3 retries and 60 seconds of accumulated backoff wait** per model step/target chain, honoring Retry-After rather than retrying early. A requested delay beyond the remaining budget fails explicitly. Caller cancellation still interrupts waits; request/network timeout configuration is separate from the wait budget.

True empty or thinking-only final output receives at most **2 additional attempts in the same step**, without replaying earlier executed tools or admitting empty assistant history. Valid tool calls, explicit internal control responses, structured payloads and visible text/image blocks are not treated as empty. Provider-owned effects may be marked `RetryUnsafe`; such responses and unresolved tool residue are not replayed. Every actual invocation retains its observed usage, including rejected/failed output, without estimating missing final tokens. Retry events remain distinct from accepted conversation messages.

## Observability

Telemetry export is opt-in. Point covo-agent at an OTLP HTTP collector (e.g. [Langfuse](https://langfuse.com), Jaeger, Grafana, or any OpenTelemetry collector) with:

```bash
export COVO_OTEL_ENDPOINT=https://cloud.langfuse.com/api/public/otel
# Langfuse uses HTTP Basic auth: base64(publicKey:secretKey)
export COVO_OTEL_HEADERS="Authorization: Basic $(echo -n 'pk-lf-your-public-key:sk-lf-your-secret-key' | base64)"
```

Everything a session does exports as an OTel trace: the session root span carries `session.id` / `langfuse.session.id`, and every LLM call (agent turns, context compression, title generation, reviews, guardrails, auxiliary providers) becomes a model span with GenAI semantic-convention attributes (`gen_ai.request.*`, `gen_ai.prompt`, `gen_ai.completion`, `gen_ai.usage.*`, `gen_ai.response.*`) so backends can compute token usage and cost. Headless, one-shot, review, background-task, and cron invocations are traced and flushed the same way.

### Read-only request observations and wall time

Streaming health checks distinguish upstream inactivity from downstream backpressure. The default 90-second upstream idle limit emits an explicit terminal error and cancels the provider; partial generation is not accepted as a completed assistant response. Forwarding a delta for more than 60 seconds logs a warning once for that delta, but never drops text, tool-call fragments, usage or terminal frames. Backpressure pauses the upstream-idle clock. EOF, stream errors and caller cancellation release owned health contexts; callers abandoning a stream must cancel its context, since a channel alone cannot signal that its consumer has gone away.

Streaming cost accounting merges usage snapshots fieldwise rather than adding repeated cumulative reports. Each invocation settles received usage once on EOF, terminal error or cancellation; unavailable final tokens are not estimated. The rollout accumulator uses the same merge semantics. Existing cost/pricing conversion rules are unchanged. Providers and custom middleware must honor cancellation; arbitrary context-ignoring callbacks or provider startup cannot be forcibly terminated.

The workspace also contains a coordinated fix in the neighboring `covonaut` checkout for cancellation-safe metrics/span forwarding and finalization. `go.mod` still selects published `covonaut v1.1.7`, which lacks those fixes and required registration identities. `GOWORK=off` remains buildable but the application refuses Agent initialization rather than claiming incomplete runtime protection. Publish/select the coordinated SDK before a standalone release; the local workspace validates both repositories together.

In-process integrations can register a `lifecycle.Observer` with `lifecycle.Global().RegisterObserver` and remove it with `UnregisterObserver`. `ModelRequest` receives value-only `pre_model_request` / `post_model_request` events, covering each actual provider-wrapper attempt, including core retries, main-model calls and dedicated auxiliary providers. Correlation includes invocation, logical call, run, session, agent, turn, and available component/subagent IDs. Main-model retries share a call ID and increment their attempt number; independent auxiliary calls have separate call IDs. Provider-internal HTTP retries are not separately visible.

Events include model/provider/kind, streaming mode, completion/failure/cancellation, redacted error summaries, elapsed attempt duration and available usage (including partial streamed usage). They expose no request/response/context pointers and do not copy prompt or tool bodies. Error summaries use the existing diagnostic redactor, not a guarantee that arbitrary provider error text contains no sensitive information. Observer mutations and panics cannot change the operation's inputs, outcome, permissions or model context; panics are logged. Callbacks run synchronously, including post-request observation before subsequent tool dispatch, may run concurrently, and should be fast. They are Go diagnostics callbacks, not new executable Shell Hook events.

`Observer.Timing`, DEBUG logs and `CovoAgent.WallTiming()` expose exclusive **wall-time occupancy**, not a causal critical path. Summaries are emitted for each turn and whole core run. The whole-run scope starts at `BeforeAgentRun` and includes compaction between turns; turn scopes start at `BeforeTurn`. They do not measure CLI preparation or queue wait before core execution. Overlaps count only once, using this priority:

1. `approval`: time inside the permission-checker callback, including automatic checks; not proof that a human was waiting.
2. `auxiliary`: auxiliary model calls, such as compression, title generation or review.
3. `model`: main provider attempts.
4. `tools`: the complete tool-batch stage, including its pre/post hooks, excluding higher-priority overlaps.
5. `overhead`: remaining gaps, including uninstrumented work and retry backoff.

These categories sum exactly to the scope's measured duration. Parallel tool durations are not summed; late auxiliary completions cannot extend a closed scope or contaminate the next run. This does **not** identify dependency-critical branches across subagents, distinguish CPU from network time, or measure pure provider network latency (stream backpressure can contribute). State is constant-size per active scope and retains only the latest completed run/turn summaries; integrations retaining event histories must impose their own limits.

With metrics enabled, `covo_agent.wall_time` reports seconds with only `scope`, `category`, and `status` labels. Filter by one scope when aggregating: adding run and turn measurements together double-counts covered time. Existing GenAI usage/latency metrics remain unchanged.

### Environment variables

| Variable | Purpose |
| --- | --- |
| `COVO_OTEL_ENDPOINT` | OTLP HTTP endpoint for traces (`/v1/traces` is appended automatically). Also implies `COVO_OTEL_ENABLED=true`. |
| `COVO_OTEL_HEADERS` | Extra HTTP headers, e.g. `Authorization: Basic ...`. Multiple headers separated by `,` or `;`; each key/value split by `:` or `=`, e.g. `Authorization: Basic ..., X-Tenant: acme`. |
| `COVO_OTEL_SERVICE_NAME` | `service.name` resource attribute (default `covo-agent`). |
| `COVO_OTEL_METRICS_ENABLED` | Opt-in OTLP metrics (`true`/`1`). Emits GenAI usage/duration counters, per-call USD cost, error counters, exclusive wall-time categories, and process gauges. |
| `COVO_OTEL_METRICS_ENDPOINT` | Metrics endpoint; defaults to `COVO_OTEL_ENDPOINT`. Langfuse only ingests traces, so target a collector for metrics. |
| `COVO_OTEL_EXPORT_INTERVAL` | Periodic export interval (default `30s`). |
| `COVO_OTEL_ENABLED` | Legacy opt-in flag; setting `COVO_OTEL_ENDPOINT` alone enables export. |

> Note: traces carry raw prompt/completion content, which is what makes token/cost analysis useful. Do not point it at a backend you do not trust with your prompts.

## Claude Code & Codex hooks

covo-agent speaks the [Claude Code hooks protocol](https://docs.anthropic.com/en/docs/claude-code/hooks) and the [OpenAI Codex hooks](https://docs.openai.com/codex/hooks/) configuration format, so hooks you already run in either tool work unchanged:

- `~/.claude/hooks.json` (user-level) and `<project>/.claude/hooks.json` (project-level) are loaded at startup; both the `Hooks` array format and the settings.json-style `hooks` map format are supported.
- `~/.codex/hooks.json` (user-level) and `<project>/.codex/hooks.json` (project-level) are loaded at startup using the Codex `{"hooks": {"Event": [{ "matcher": ..., "hooks": [{ "type": "command", ... }]}]}}` format (only `command` handlers; `timeout`/`timeoutSec` in seconds; matcher `"*"` matches all tools).
- Codex and Claude Code share the same camelCase event names, so hooks from both sources land in the same buckets and can be mixed freely: `PreToolUse`, `PostToolUse`, `UserPromptSubmit`, `Stop` (already honored by the stop gate), and `SessionStart`. `Notification`-style hooks can be registered as `Async`.
- Hooks receive the standard JSON payload on stdin (`hook_event_name`, `session_id`, `cwd`, `tool_name`, `tool_input`, `tool_response`, `prompt`, plus Codex's `model`, `permission_mode` — `plan`/`bypassPermissions`/`acceptEdits` — and `source`) and return a decision on stdout: `approve`/`allow` allows, `deny`/`block` stops the operation (PreToolUse blocks the tool call, UserPromptSubmit aborts the run), and `ask` is treated as fail-open.
- The existing `COVO_ACCEPT_HOOKS` allowlist and per-hook timeout/circuit-breaker protections apply. With the default `COVO_ACCEPT_HOOKS=false`, a hook command runs only after it has been allowlisted (interactive confirmation or `COVO_ACCEPT_HOOKS=true`) — hook registration is skipped until then.
- `.covo-agent-hooks.json`, the Claude Code `.claude/hooks.json`, and the Codex `.codex/hooks.json` files are all hot-reloaded (500ms poll), so policy changes take effect without a restart.

| Variable | Purpose |
| --- | --- |
| `COVO_CLAUDE_HOOKS_DISABLED` | Set `true` to skip loading Claude Code hooks. |
| `COVO_CLAUDE_HOOKS_PATH` | Extra hooks files, colon-separated, loaded after the user/project files. |
| `COVO_CODEX_HOOKS_DISABLED` | Set `true` to skip loading Codex hooks. |
| `COVO_CODEX_HOOKS_PATH` | Extra hooks files, colon-separated, loaded after the user/project files. |

### Optional content-bound hooks

Add covo-agent's `content_paths` extension to a command handler to bind its approval to specific script files or managed directories. It is supported in the project, Claude Code, and Codex formats, including hot reload. For example, in `.covo-agent-hooks.json`:

```json
{
  "hooks": [{
    "event": "PreToolUse",
    "matcher": "read|bash",
    "command": "sh scripts/hooks/check.sh",
    "content_paths": ["scripts/hooks"]
  }]
}
```

- Paths are relative to the workspace, not the hooks configuration file; absolute paths are also accepted. Content-bound commands run with the approved workspace as their working directory. Declare the script and all dependencies you want covered; arbitrary shell commands are not analyzed for dependencies.
- Existing command-only allowlist entries do **not** approve declared content. `COVO_ACCEPT_HOOKS=true` explicitly enrolls the current content at registration/reload, or an embedding host can call `ShellHookManager.ApproveHook(spec)` and then register it. Content grants persist in `hook-trust.json` and bind the workspace, event, matcher, command, async/timeout settings and declared paths. Once enrolled, removing `content_paths` cannot fall back to an old command-only grant; intentional opt-out requires `ApproveHook` with an unbound specification.
- Every launch rechecks SHA-256 content, names and permissions within the hook's timeout budget. Changes, missing files, symlink roots/entries, special files, unreadable content or unavailable trust state prevent launch. A synchronous validation failure blocks the triggering operation and does not trip the fail-open circuit breaker; async failures log a warning without cancelling the parent. Unapproved hooks found during loading/reloading are skipped with a warning.
- Each check allows at most 64 declared paths, 4,096 total file/directory entries and 64 MiB of file data. Workspace/filesystem roots cannot be declared. All entries, including caches and generated files, are covered: prefer narrow script/dependency paths rather than virtual environments or directories that the hook writes into.

Hooks without `content_paths` retain command-only approval behavior unless that workspace/event/command was previously content-bound. Synchronous handlers also accept `on_failure: "continue" | "block"` (`onFailure` in nested hook config formats, defaulting to `"continue"`): `"block"` fails closed on execution errors, timeouts, or invalid JSON output without tripping open via the circuit breaker, and withholds tool output on `PostToolUse` failures. Multiple synchronous hooks on the same event run in sequence until one blocks, combining non-empty `context` notes. Root-session `SessionEnd` hooks and post-session curator pipelines are skipped when spawned child subagents shut down. This is an opt-in pre-launch integrity check, not a sandbox or an immutable execution snapshot: it does not cover undeclared interpreters/dependencies or prevent concurrent changes after validation.

## External agent delegation

covo-agent can delegate standalone, self-contained tasks to external coding agents that run as their own processes via the `external_agent` tool. Supported providers:

- **Claude Code** — driven over its `stream-json` control protocol, the same transport the official [Claude Agent SDK](https://code.claude.com/docs/en/agent-sdk/overview) uses: the provider performs the `initialize` handshake, streams the prompt over stdin, answers `can_use_tool` permission control requests (auto-approving read-only tools, denying everything not explicitly allowed), delivers an `interrupt` on cancellation, and collects the final `result` message. Requires Claude Code `>= 2.0.0` (checked via `claude --version`).
- **OpenAI Codex** — driven over its `app-server` protocol (`codex app-server --stdio`), the same JSON-RPC-over-stdio transport the official [Codex SDKs](https://developers.openai.com/codex/app-server) and the VS Code extension use: the provider performs the `initialize` → `initialized` handshake, creates an `ephemeral` thread, runs one `turn`, answers approval server requests unattended (command/file approvals are declined — or allowed under `permission_mode: bypassPermissions` — permission upgrades and user-input prompts are denied), sends `turn/interrupt` on cancellation, and returns the message with `phase: "final_answer"` (falling back to the latest unphased agent message). Requires Codex `>= 0.136.0` (checked via `codex --version`).
- **opencode** — `opencode run`.

No product SDK is installed; each provider drives the product's own CLI (the same binary those SDKs wrap). The task must be fully self-contained since the external agent cannot see the current conversation. `permission_mode` (`default`/`acceptEdits`/`plan`/`bypassPermissions`) applies to Claude and Codex; `allowed_tools`/`disallowed_tools`/`max_turns` are Claude-specific; `model` applies to Claude and Codex.

Each provider is usable only when its CLI binary is installed, signed in, and on `PATH`. `COVO_EXTERNAL_AGENTS` controls which providers are exposed:

| Value | Effect |
| --- | --- |
| `all` (default) | Register every known provider (Claude Code, Codex, opencode). |
| `claude,codex` | Register only the listed providers (comma-separated). |
| `off` / `none` | Disable delegation; the `external_agent` tool is not exposed. |

## Troubleshooting

Run the environment and configuration checks:

```bash
covo-agent doctor
covo-agent doctor --fix
```

Common checks include:

- home, configuration, credential, session, and skill paths;
- provider key and model configuration;
- Git and browser availability;
- terminal color, clipboard, multiplexer, and keyboard capabilities.

Interactive warnings are written to `~/.covo-agent/covo-agent.log` so they do not corrupt the alternate-screen TUI. Interactive, ACP and MCP-server logging uses a 256-entry asynchronous queue: each accepted write is at most 64 KiB, so queued payloads occupy at most 16 MiB plus one in-flight write. Full queues and oversized writes return an explicit drop error; cumulative loss markers are written when possible, and shutdown reports loss/write errors to stderr. Shutdown waits at most 2 seconds for diagnostic draining and reports a timeout rather than claiming a successful flush.

The live file rotates at local midnight or 8 MiB. Daily archives use `covo-agent-YYYY-MM-DD.log`; additional same-day segments have a numeric suffix. Cooperating writers share a directory lock and reopen rotated handles. Managed live/archive files are capped at 8 MiB each and 64 MiB total, retaining newest tails when pre-existing files exceed the file limit. Oldest archives are removed to make room; unrelated files are not pruned. Set `logging.retain_days` or `COVO_LOG_RETAIN_DAYS` to change the default 7-day age window; the byte limit still applies.

### Incremental rollout persistence

`COVO_ROLLOUT=true` records full model requests/responses, tool results and subagent edges in an ordered SQLite event journal. Events are committed incrementally instead of retaining completed turns and request snapshots in the live recorder. Full history is reconstructed for `Get`, replay and export, with legacy snapshot records remaining readable. Explicitly loading/exporting a full history still requires memory proportional to that history. Capture is bounded by configurable storage limits (`COVO_ROLLOUT_MAX_PAYLOAD_BYTES`, default **64 MiB** per field/block, and `COVO_ROLLOUT_MAX_BYTES`, default **256 MiB** shared across a root rollout and its spawned child rollouts): oversized or over-budget payloads are replaced with SHA-256/byte-count omission markers while preserving turn/tool/subagent lifecycle structure and marking `completion_status=closed_with_partial_payloads`.

Rollout/audit data does **not** use the lossy diagnostic queue or log retention quota. Persistence failure stops further model requests and retains uncommitted events; up to 64 pending events are buffered, then producers backpressure rather than evicting data. Event retries are sequence-idempotent, including uncertain commit outcomes. A subsequent user run attempts a bounded flush before resuming; embedding hosts can also call `Recorder.Flush`. Pending data is still only in memory until storage recovers, so an error is not a durability guarantee across process exit or power loss.

With rollout recording enabled, storage initialization failure is fatal instead of falling back to unbounded in-memory tracing. Interrupted/cancelled runs attempt independent bounded persistence, and successful stream completion is not delivered until the interaction has been recorded. Standalone `NewRecorder` callers that omit `Store` retain the explicit legacy in-memory mode.

### Generated output versus observed conversation history

Inference `Response` remains the generated output, including failed/partial attempts. It is not proof of acceptance. A separate `history` revision stream observes the SDK state after message insertion and at run/turn/model boundaries. Post-model rewrites, suppressed responses, rejected message writes, tool-output replacements, compaction and session changes therefore do not overwrite the original inference. Revisions replace a positional suffix, retaining previous versions and ordering without matching identical text to guessed inference provenance. Native message IDs, blocks and metadata are retained when present.

`Rollout.ObservedHistory()` reconstructs the latest observed state; missing observations in old traces mean **unknown**, never "all generated output was accepted." Journal recovery, full-snapshot save, export/import and trace reduction preserve these revisions. The trace graph keeps them separate under `histories`, labelled `observed_state_not_disk_verified`: observing SDK state does **not** prove successful session-database persistence, nor capture every transient direct state mutation between observation points. Legacy replay continues to be inference-level replay, not an accepted-history reconstruction.

Logical provider-dispatch requests are detached after model-preparation hooks and before calling the provider wrapper stack, so later request/schema mutations cannot rewrite the recorded prompt. They are not network-wire captures. Trajectory user entries are emitted only after the SDK accepts the final message, including queued/steered input, and remain force-redacted. `UserPromptSubmit`-denied input and rejected message writes do not create prompt entries. Rollouts retain their existing verbatim policy.

### Native MCP evidence

With `COVO_ROLLOUT=true`, MCP calls record separate, correlated admission/finish events in `mcp_evidence`. Admission retains the original SDK caller's ID/name/argument bytes, the nested dispatch identity, effective remote arguments, and the admitted connection/catalog revision and local parameter contract. Bridge review remains bound to that same contract. Generic MCP calls, reviewed `tool_call` calls and Code Mode host delegation use the same path; evidence adds no permission, schema-review or Plan-mode bypass.

Finish events retain the MCP client's unflattened result value, including `structuredContent`, image/resource blocks and `_meta`, plus native RPC error values when available. They do not reconstruct evidence from conversation text, so history removal, compaction, result shortening or a later catalog/connection replacement cannot rewrite it. This is not a full network capture: HTTP headers, outer JSON-RPC envelopes and unknown fields discarded from tool listings are not reproduced. The recorded contract is the local admitted catalog projection. The model-visible output format remains unchanged.

Each payload (caller/dispatch arguments, effective arguments, contract, result or error) has a **1 MiB raw-byte retention limit**. At/below the limit, bytes are base64-encoded in JSON to preserve exact byte content. Above it, only SHA-256, byte count and an explicit omission reason remain; partial JSON is never presented as complete evidence. This bounds retained evidence, not the existing transport's response allocation or total trace size. Evidence follows rollout's **verbatim local-storage policy**, may contain sensitive call data, and is included in explicit trace exports. It does not read/copy connection headers, environment variables or authentication configuration, but sensitive values supplied inside call arguments/results remain possible. No new external sink is added; disabled rollout creates no evidence records.

Admission evidence must persist before invoking the client. A persistence failure after dispatch explicitly reports that the remote operation **may already have completed** and must not be retried automatically; it pauses subsequent model work under the existing rollout failure policy. Recovering pending evidence never reissues the remote operation. A missing finish event means an **unknown outcome**, not proof of non-execution. A returned MCP value (including `isError`) is not a success or safety certification. Journal recovery, full-snapshot save, export/import and trace reduction preserve these independent events.

## Development

Before building, make sure the local module paths declared in `go.mod` are available in the workspace.

```bash
go build ./...
go test ./...
go vet ./...
```

Build the runnable binary after making changes:

```bash
go build -o bin/covo-agent ./cmd/covo-agent
```

Before submitting changes, run the build, test, and vet commands above and rebuild the executable.

## License

This project is licensed under the [GNU Affero General Public License v3.0](LICENSE) (`AGPL-3.0`).
