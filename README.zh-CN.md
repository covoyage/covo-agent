# covo-agent

<p align="center">
  <img src="logo.png" alt="covo-agent" width="200">
</p>

简体中文 | [English](README.md)

`covo-agent` 是一个运行在终端中的通用型 AI Agent，提供 general、code 与 cyber 三种工作模式。它面向日常知识工作、软件开发、侦察与验证、自动化、持久上下文管理和外部系统协作，并通过交互式 TUI、工具、记忆、技能、安全控制与可扩展集成提供完整工作流。

![covo-agent 终端界面](screenshots/index_zh.png)

## 主要能力

- **终端交互工作流**：流式回复、工具状态、鼠标选择、会话历史、模型选择器、主题和 Shell 补全。
- **多种运行方式**：交互式 TUI、单次输出，以及受策略约束的无头运行。
- **编程工具**：文件搜索与编辑、补丁应用、Shell 执行、代码分析、Review、测试生成、Git Worktree 和检查点。
- **安全模式**：自主侦察、验证与利用。父 agent 先在 `scan_profile.allowed_hosts` 设置操作者授权的主机，再运行面向主机或 URL 的 `scan` 配方（nmap、subfinder、ffuf、nuclei 等）。已知的次级目标也会校验，任意网络 `extra` 参数会拒绝。本机原生扫描进程遵循已启用系统沙箱的子进程网络禁用策略；默认或 workspace 配置不会在系统层强制目标白名单。finding、asset、coverage 和 HTTP replay 证据写入 engagement 台账。
- **有限的原生 Web 检查**：本地缺少 `curl` 时，`scan` 的 curl 配方可在无额外参数的情况下执行一次受范围约束的 Go HTTP GET。`web_param_probe` 只对已录制 GET 请求的一个现有 query 参数发送无害标记。两者只产出证据，不等于漏洞结论或完整模板/浏览器扫描。
- **Web 证据流程**：`web_context` 汇总端点，不返回原始请求头和正文。`csrf_retest` 从已录制 GET 刷新 token 后向同源表单发送一次 POST；必须有主机授权和 POST 审批，不返回或保存新 token。POST 成功并不能替代阴性对照，也不等于确认 CSRF 漏洞。
- **持久上下文**：会话、记忆 Provider、技能、目标、快照、承诺事项、Profile 和项目级配置。
- **灵活的模型接入**：支持 OpenAI、Anthropic、Gemini、Xiaomi、OpenRouter，以及兼容 OpenAI 协议的自定义 Provider。
- **安全控制**：审批门、允许/拒绝策略、敏感信息脱敏、URL/路径检查、系统沙箱、审计日志和死循环恢复。
- **扩展集成**：MCP Server、ACP、LSP、插件、扩展、通信网关和自定义 Provider。

## 环境要求

- 从源码构建需要 Go **1.25.0** 或更高版本。
- 至少配置一个模型 Provider 的 API Key 或登录凭据。
- 推荐安装 Git，以启用检查点、Worktree、Review 和仓库感知能力。
- Chrome 或 Chromium 为可选依赖，用于完整的浏览器工具体验。

macOS、Linux 和 Windows 上的部分能力可能有所不同。可以运行 `covo-agent doctor` 检查当前环境。

## 安装

一条命令安装最新版本：

```bash
curl -fsSL https://raw.githubusercontent.com/covoyage/covo-agent/main/install.sh | bash
```

脚本会根据你的操作系统和架构，从 GitHub Releases 页面下载对应二进制，安装到 `~/.covo-agent/bin` 并加入 `PATH`。如需安装指定版本，可传 `--version <版本号>`；如不想修改 shell 配置文件，可加 `--no-modify-path`。

macOS 或 Linux 可通过 Homebrew 安装：

```bash
brew install --cask covoyage/tap/covo-agent
```

Windows 可通过 Scoop 安装：

```powershell
scoop bucket add covoyage https://github.com/covoyage/scoop-bucket
scoop install covoyage/covo-agent
```

GitHub Releases 页面也会提供归档文件和校验和。

通过 Go 安装最新版本：

```bash
go install github.com/covoyage/covo-agent/cmd/covo-agent@latest
```

二进制会安装到 `GOBIN`；未设置 `GOBIN` 时，则安装到 `$(go env GOPATH)/bin`。请确保对应目录已加入 `PATH`。

> 注意：`go install ...@latest` 与源码构建都会自动从模块代理解析全部依赖，无需任何本地模块配置。详见[从源码构建](#从源码构建)。

### 从源码构建

源码构建使用 `go.mod` 中声明的依赖目录结构；所有依赖都会自动从模块代理拉取：

```bash
mkdir covoyage && cd covoyage
git clone https://github.com/covoyage/covo-agent.git
cd covo-agent

go build -o bin/covo-agent ./cmd/covo-agent
```

可选：将二进制安装到 `PATH`：

```bash
install -m 0755 bin/covo-agent "$HOME/.local/bin/covo-agent"
```

如需基于依赖的本地检出构建，请使用 Go workspace 而不是 `replace` 指令 —— 提交到仓库的 `replace` 会破坏 `go install ...@latest` 与发布构建，而 workspace 只在本地生效：

```bash
go work init .
go work use ../covonaut   # 依赖的同级检出目录
```

`go.work` 已被 git 忽略。用 `GOWORK=off` 可强制使用已发布的模块版本构建。当前选中的已发布 SDK 不具备逐步工具注册身份保护，因此仍可编译，但会**明确拒绝初始化 Agent**；独立发行前必须先发布并选择配套 SDK，不提供无保护运行降级。

## 快速开始

配置 Provider 和默认模型：

```bash
covo-agent setup
# 后续也可以重新打开 Provider/模型选择器
covo-agent model
```

也可以显式管理凭据：

```bash
covo-agent auth add OPENAI_API_KEY=your-key
covo-agent auth list
```

`covo-agent auth login github` 使用 GitHub OAuth 设备流登录。`openai`、`anthropic`、`gemini` 的登录是在浏览器中打开对应 API key 页面，然后把密钥粘贴到终端保存（并非 OAuth 流程）。

进入项目目录并启动交互式 TUI：

```bash
cd your-project
covo-agent
covo-agent "找出失败的测试，修好后再跑一遍"
covo-agent --continue
covo-agent --session
covo-agent init .
```

不启动 TUI，执行一次任务：

```bash
covo-agent -p "总结当前仓库"
covo-agent --print "审查未提交的修改" --json
```

运行受约束的无头任务：

```bash
covo-agent exec "找出测试失败的原因" \
  --tools read,grep,glob,bash \
  --allow 'bash:go test *' \
  --deny 'bash:rm *' \
  --permission smart \
  --add-dir ../shared-lib \
  --output-format streaming-json
```

## 运行模式

| 模式 | 示例 | 适用场景 |
| --- | --- | --- |
| 交互式 TUI | `covo-agent` 或 `covo-agent "prompt"` | 迭代开发、工具调用、审批和会话管理 |
| 续跑 | `covo-agent --continue` | 恢复当前目录最近一次会话 |
| 初始化 | `covo-agent init .` | 生成 `AGENTS.md` 项目约定 |
| 单次打印 | `covo-agent -p "prompt"` | 脚本或一次性终端回复 |
| 单次 JSON | `covo-agent -p "prompt" --json` | 结构化自动化输出 |
| 无头执行 | `covo-agent exec "prompt"` | 使用明确策略的非交互 Agent 任务 |
| 安全模式执行 | `covo-agent exec --mode cyber "map hosts on example.com"` | 非交互侦察运行 |
| 安全模式定时任务 | `covo-agent cron add recon '@daily' 'map hosts'` | 定时侦察任务 |
| 无头 JSON 流 | `covo-agent exec "prompt" --output-format streaming-json` | 文本、工具调用和错误的 NDJSON 事件流 |
| 结构化输出 | `covo-agent -p "prompt" --output-schema schema.json` | 最终回答必须符合 JSON Schema |

常用全局参数：

```text
--provider <name>          临时覆盖 Provider
--model <name>             临时覆盖模型
-c, --continue             恢复当前目录最近一次会话
--session                  启动时打开会话选择器
--mode general|code|cyber  选择 Agent 模式
--session-id <id>          恢复或创建指定会话
--sandbox <profile>        workspace、read-only、strict、devbox、off 或自定义配置
--system-prompt <text>     替换默认系统提示词
--append-system-prompt     追加系统提示词
--permission               TUI：ask|auto|full；exec：smart|full|off
--add-dir <path>           额外工作区目录（可重复，最多 16 个）
--yolo                     跳过审批提示（高风险）
-p, --print                运行一次 prompt 并打印结果（不进入 TUI）
--output-format            text、json 或 streaming-json
--output-schema            约束最终回答的 JSON Schema
```

使用 `covo-agent --help` 查看完整且与当前版本一致的参数列表。

待处理的 Steering 消息（如 `/steer` 或交互会话中的子 Agent 完成通知）会唤醒 `sessions_wait` 的任意子任务等待或指定子任务等待，不会取消当前运行或子任务。进入等待前和等待期间每 200 毫秒检查一次，消息会在下一次模型请求前注入。普通背景上下文和排队的 follow-up 不会打断等待。

交互会话的子任务完成唤醒按代际隔离。结果会**先保存**到启动子任务时固定的父会话，再通知 UI。停止会使自动工作失效，包括仍在准备 prompt/模型请求的阶段；旧子任务可以继续完成并保存结果，但不能重新启动或 Steering 后续新任务。停止或配置变更后，新的、已被接受的显式请求（包括用户明确排队的 prompt）会为符合条件的自动工作建立新代际。Plan 模式不新启动自动回合或新提交完成结果 Steering，但不会撤回阶段切换前已经投递的上下文；单独切回 Act 不会重放积压消息。Agent/会话/执行阶段变更、准备历史回退或退出 UI 时，旧预约会失效。

自动回合与普通提交串行准入，在准备完成和真正分发模型请求前复验。它只预览已获准代际内的消息，不提前清空旧消息或其他代际；模型成功读取且确认 inbox 上下文已进入持久化会话历史后，才确认消费。在消费前被拒绝/取消、模型调用失败或上下文未持久化的结果仍保留；之后停止不会撤销已经完成的持久化投递。自动处理失败会暂停后续自动重试，等待明确输入。持久化失败不会触发自动唤醒。运行中完成结果的 Steering 仍保留 inbox 持久化后备，因此是**至少一次**而非恰好一次投递，之后显式请求可能再次看到已注入的结果。

唤醒控制状态只属于当前 UI 进程，不随重启恢复；保存的结果仍可读取，但新 UI 不会自动接管旧代际。同一会话内替换 Agent 会保留会话身份和用户明确排队的 prompt；旧 Agent 关闭后，晚到的子任务仍能向原 inbox 保存结果。

新投递的普通/自动 inbox 和交互子任务完成 Steering 都是低信任的 **user 角色数据**，来源名为 `covo_inbox`、`covo_subagent_result`，不是 system 指令或新的真人请求。来源字段和正文以 JSON 转义装入宿主封套，短文本或看似已包装的输入也不会跳过。可信 system 提示单独使用固定文字，不插入外部正文；来源标签仅用于溯源，不授予权限，也不证明真实性。Stop/Plan、范围、审批和 schema 审阅规则保持有效，子任务声称完成仍需验证。

自动回合确认消费时要求持久化历史中的 user 角色、来源名、代际/消息身份及完整封套均匹配。来源名可随会话恢复保留，不依赖通用 metadata 是否落盘。外部完成 Steering 不会计作真人 prompt 轨迹；真人 Steering，以及用户直接引用同样封套文字的输入保持原有语义。显式 inbox 的既有 drain 行为和至少一次投递语义不变。

这是投递角色边界，**不是** prompt injection 沙箱，也不能保证模型行为。本批不改写用户/项目指令、工具结果角色、压缩摘要或任意可信插件的状态改写。旧 system 角色 inbox 记录缺乏可靠来源信息，**不通过文本猜测迁移**，保留原角色；不希望复用旧高优先级上下文时应新建会话。

MCP 工具列表变更通知会在后续发现或调用前刷新目录，同一轮 Agent 运行内即可生效。列表会完整分页并仅发布稳定快照；每次成功刷新都会推进连接的目录版本，桥接调用需要重新审阅 schema。刷新失败时保留旧快照但明确报错，自动重试冷却 5 秒；可用 MCP 工具的 `refresh` 操作立即重试。原有沙箱和审批检查保持有效。

匹配的 Agent 目录通过有界弱引用索引复用不可变的搜索/schema 准备结果。连接身份、目录版本、权限、输出预算与 schema 审阅状态保持独立；索引不会让已结束 Agent 的 schema 持续存活。测量范围与复现命令见[工具目录](docs/tool-catalog.md)。

### 宿主配置来源

ACP、`gateway start` 和 `mcp serve` 在**合并配置、注册 Provider 或启动 MCP 之前**，对项目配置实施仅数据策略；全局/profile 配置仍由宿主控制。项目仅可覆盖 `provider`、`model`、`mode`、`scoped_models`、`model_config`、`display`、`tools`；其他顶层段落按来源路径/字段明确记录并忽略，包括 MCP、环境变量、技能、Provider 定义、辅助端点、审批、文件范围、执行/上下文策略、Computer Use 和自定义模式。整段过滤，不允许项目通过同名条目向可信服务器注入环境或参数。

本地交互终端继续支持项目配置。非交互运行（`exec`、`-p`/`--print`、`review`）默认采用同样的仅数据项目策略，除非通过 `--trust` 显式信任当前目录（持久化于 `~/.covo-agent/project-trust.json`）；被显式标记为 `untrusted` 的目录会拒绝 `--trust`。项目文件按稀疏覆盖读取：未声明的 provider/model/mode 不再引入另一套默认值。项目 YAML 损坏会明确报错，不再静默回退。`Config.ConfigSources()`、`IgnoredProjectFields()` 返回不包含正文的独立诊断；宿主配置重载保留原项目目录、profile 与策略，涵盖技能设置回调；ACP 按客户端 cwd 读取，而非服务器进程 cwd。技能设置更新读取/保存原始 profile 文件，不把项目合并视图写回全局；持久化成功后才更新运行中设置。

执行策略文件（`policy.yaml` / `.covo-agent-policy.yaml`）支持可选的 `canonical_matching: true`，对命令规则与 `prompt_user` 前缀启用 Unicode NFC + 大小写折叠规范化匹配（默认保持精确匹配）。图片读取（`read_image`、`view_image`）无条件校验解码尺寸/像素上限（单边 `16384`、总计 `4000 万`像素防解压炸弹），并支持可选的 `safe-image-decoder` 特性开关进行去 EXIF/元数据重编码及 JPEG 方向校正。交互式 TUI 会在提交或退出时自动清理未使用的剪贴板粘贴临时图片（不触碰用户原有文件），并在 Steer 刚发出后的短暂窗口内吸收一次误触 Esc 防止误中断。SQLite 会话列表采用 `(updated_at DESC, id DESC)` 确定性排序、定向索引与触发器维护的 `message_count`。后台 `process wait` 响应上下文取消立即返回，`process poll` 在进程已退出但管道仍在排空时显式标注 `draining: true`。

这是配置来源边界，不是沙箱，也不认证任意文件内容；全局/profile 路径和嵌入宿主直接提供的配置仍由宿主负责。既有 Hook、技能、工具、审批及工作区策略继续独立生效。

### MCP 受控直显

可信 MCP server 配置可用 `always_direct_tools: [精确工具名]` 显式选择直显工具，名称为 server 内部工具名，不支持通配符，默认空。每个模型步骤前刷新目录并协调自有直显绑定；最多 **8 个工具、完整 JSON 定义合计 16,000 个 UTF-8 字节**。超限、缺失、冲突或暂不可用的选择会明确诊断，并保留原发现路径，不截断 schema。Lean 可保留这些绑定，但活跃 toolset、角色/名称过滤、Plan 与传输可用性继续生效。

仅本模型步骤实际收到的完整定义算作 schema 审阅。调用仍委托原 MCP 传输，绑定相同连接/目录 revision 与 schema 指纹，保留审批后的复验和原生证据；直显不授予执行权限。`mcp list` 会统计并标注当前生效的直显工具（`direct_count`、`direct_tools`、`direct: true`）与工具注解。目录或本地注册改变/移除后拒绝旧调用，后续步骤重新协调绑定；没有模型步骤 schema 的宿主直接调用须使用原有发现/桥接路径。

MCP Streamable HTTP 在已建立会话收到 `HTTP 404`（含通知流与 elicitation 回复 POST）时视为会话过期：立即中止在途请求且**不自动重放调用**，下次操作在调用方超时内重新握手，并在关闭或握手半途放弃时对 `Mcp-Session-Id` 发送单次 `HTTP DELETE` 释放会话。标准 MCP 工具 `annotations`（`readOnlyHint`、`destructiveHint`、`idempotentHint`、`openWorldHint`、`title`）保留在发现与审计元数据中；仅在自动（`smart`）审批模式下且未命中 `MCPTool(...)` ask/deny 规则或 Plan 模式限制时，`readOnlyHint: true` 优先于 `destructiveHint`/`openWorldHint` 免除交互审批。

### 逐步本地工具注册身份

每个模型步骤在工具选择及模型准备 Hook 之前，捕获完整本地注册表的注册身份，并脱离复制 schema、Hook 和并发属性。替换、移除或重新注册同名工具都会使待执行旧调用失效，即使 schema 或 Tool 指针相同。审批/中间件之后及最终分发准入时再次复验；过期调用以真实错误交给模型下一步重新决策，不自动重试副作用。已经获得最终分发准入的调用仍在原实现及原 after-hook 上完成。中途新增注册到下一步骤才可调用。

调度、`tool_search`/`tool_describe`、本地 `tool_call` 桥接及 Code Mode 统一使用所属步骤的视图。Lean 选择仍只是可见性，不新增调用白名单；未直接列出的已注册工具继续遵守既有发现、schema 审阅、Plan 与审批要求。嵌套调用继承该步骤；步骤外宿主调用在入口捕获新作用域。已结束、拒绝或取消步骤留下的 context 不能自行刷新身份；Provider 重试保留原步骤，下一模型步骤重新捕获注册表。MCP 的连接/目录版本机制保持独立不变。

Tool 及包装器应在运行前完成配置；运行中变更必须通过 `RegisterTools`/`UnregisterTools`，不能直接修改借出的 Tool 指针。此绑定不冻结闭包内部状态，不拦截可信代码直接调用 Func，也不是 OS 沙箱。应用初始化前强制要求 SDK 身份保护能力；保持已发布 v1.1.7 依赖时可构建，但会明确拒绝执行，须先发布并选择配套 SDK。

### 指令上下文的字节预算

启动时的项目指令保留最近同名文件优先和现有向上五级查找规则：项目部分合计最多 **16,000 个渲染后的 UTF-8 字节**，单文件最多 **8,000 字节**；`~/.covo-agent/SOUL.md` 独立限 **8,000 字节**。记忆保留通用 section-aware helper 的骨架优先语义，**仅在 PromptBuilder 出口增加 12,000 字节硬帽**。显式 `--system-prompt` / `--append-system-prompt`、standing orders、稳定/动态指引及独立来源之间的分隔符不受这些帽限制，因此这不是整个 system prompt 的总限额。来源标签、转义、内部间隔和截断提示均计入；非法 UTF-8 文件明确跳过并诊断，威胁扫描先于截断。

本地文件工具和本地终端路径提示会在首次访问子目录时发现受支持的指令文件，顺序确定，并校验真实路径不越出工作区。只读调用可以完成；相关有副作用调用会被拒绝，直到一次成功模型请求实际收到指令，再按原有规则重新尝试。投递使用名为 `covo_project_context` 的 user 角色数据，**每次最多 8,000 字节，含完整 JSON 封套**；共用的固定宿主策略另计。超预算来源保留待后续投递；直接/嵌套调用不能绕过。数据放在完整工具结果之后，不拆散 assistant 工具调用与结果；失败、取消或重建后丢失该数据的模型请求不会消费待处理指令。它既不形成新的真人任务，也不授予文件写入版本基线。

隐式目录读取遵守读取安全与 deny/ask 策略，不自行发起审批，不为 ACP/editor、远程或 MCP 操作读取本地替代指令。不可用、非法或被拒绝的来源会明确报告，而非授予权限或阻止无关的已授权工作。发现状态按运行实例、会话和后端隔离；它不是文件监控器或 shell 路径解析器，终端路径提取仍是启发式。活跃的 `covo_project_context`（最新 ACP 宿主简报及最多 16,000 字节已观察子目录指引）在完整上下文压缩后保序去重恢复，被淘汰项在再次访问时重新投递。工作区与外部生态技能的发现与读取统一校验当前读路径策略、符号链接根边界、`extraWorkspaceRoots` 与 `workspaceOnly`（启用 `workspaceOnly` 时跳过 `$HOME` 个人生态目录）。内联 `data:` 图片的上下文 Token 估算仅解析头部宽高（`PNG`/`JPEG`/`GIF`/`WebP`），不做整图解码也不按 Base64 文本长度暴涨。`/context` 提供脱离内部状态的来源字节计数、截断/省略原因及运行时投递状态；启动来源检查是预期重建，不是上次实际请求的证明。

### 工具输出采集限额

`run_code` 的 stdout 和普通诊断 stderr **各保留最多 100 KiB**；后台 `process` 的 stdout/stderr 合计**每个进程最多保留 200,000 字节**。采集器保留固定头部和滚动尾部，超限后继续排空，并插入省略提示，不会因截断而切开有效 UTF-8 字符。这些是输出采集限额，不是执行程序、宿主工具或同时运行进程数的内存沙箱。

返回字段包括 `output_bytes`、`retained_bytes`、`omitted_bytes`、`truncated`、`output_complete` 和 `output_drain_timed_out`；`run_code` 另有各输出流的字节总数。计数基于原始输出字节，不计省略提示或显示规范化；`run_code` 仍可能裁掉首尾空白。进程 poll/wait 预览另有限额（1,000/2,000 字节），list 预览为 200 字节，相应省略量包括显示省略。`process log` 分页的是有限的保留视图，offset 和 `total_lines` 针对该视图（含省略提示），而非原始完整输出。

进程退出与管道完成分别报告：直接子进程退出后，最多再等 **2 秒**排空被后代继承的管道，超时则关闭读取端并标记采集不完整，不修改子进程退出码。进程刚退出但仍在排空时，可能暂时显示 `output_complete=false`。`output_complete=true` 只表示读到了输出流结尾，不代表没有省略字节。排空超时不会终止主动存活的后代进程，需另行管理其生命周期。

Code Mode stderr 同时承载逐行工具请求。普通诊断行可以超过采集限额，仍会被排空；超过 100 KiB 的 JSON/IPC 帧会明确拒绝，工具响应限制在略小于 1 MiB，以适配生成 SDK 的 scanner。已接受的嵌套调用仍然串行，并遵守原有调用次数及审批限制。协议读写失败会显式报错，执行出错时也保留输出采集元数据。宿主回调必须响应 context 取消：采集泵在取消后停止等待，但不能强行停止忽略 context 的 Go 回调。这不是对任意宿主工具结果对象的流式序列化限额。

## 命令地图

| 范围 | 命令 |
| --- | --- |
| 初始化与诊断 | `setup`、`model`、`config`、`auth`、`doctor`、`status`、`version`、`update` |
| 会话与知识 | `session`、`memory`、`skill`、`dreaming`、`commitments`、`backup`、`restore`、`migrate` |
| 编程工作流 | `analyze`、`review`、`pr`、`testgen`、`worktree` |
| 集成能力 | `mcp`、`acp`、`lsp`、`gateway`、`pairing`、`plugin`、`ext`、`package` |
| 个性化 | `profile`、`language`、`theme`、`features`、`template` |
| 自动化 | `exec`、`cron`、`heartbeat`、`completion` |

每个命令都有独立帮助页面：

```bash
covo-agent session --help
covo-agent gateway --help
covo-agent mcp --help
```

支持 Bash、Zsh、Fish 和 PowerShell 补全：

```bash
covo-agent completion zsh > "${fpath[1]}/_covo-agent"
covo-agent completion bash > ~/.local/share/bash-completion/completions/covo-agent
```

## 配置

默认全局配置文件：

```text
~/.covo-agent/config.yaml
```

项目可以通过 `.covo-agent.yaml` 覆盖全局配置。加载器从当前目录向上查找，并在 Git 根目录或用户主目录停止。

最小配置示例：

```yaml
provider: openai
model: gpt-5.6
mode: code
```

YAML 中的环境变量会被展开，因此敏感信息可以保留在配置文件之外：

```yaml
custom_providers:
  - name: Local
    protocol: openai/chat
    base_url: ${CUSTOM_BASE_URL}
    api_key_env: CUSTOM_API_KEY
```

通过 `covo-agent auth` 管理的凭据保存在 `~/.covo-agent/.env`，文件使用受限权限。项目环境变量和进程环境变量可以覆盖配置值。

Profile 使用独立的数据目录：

```text
~/.covo-agent/profiles/<profile>/
```

可以设置 `COVO_PROFILE`，或使用 `profile` 命令选择 Profile。

设置 `COVO_USER_AGENT` 可覆盖发送给 LLM 提供方的 `User-Agent` 请求头（默认值为 `covo-agent/<version>`）。

终端 diff 与代码块默认带语法高亮：diff 行级着色 + token 级语法高亮（语言按文件扩展名识别），高亮配色跟随当前主题，覆盖审批 diff、编辑后 diff 预览、写入内容预览与助手消息中的代码围栏。设置 `COVO_SYNTAX_HIGHLIGHT=false` 可全局关闭。

## 数据目录

| 路径 | 用途 |
| --- | --- |
| `~/.covo-agent/config.yaml` | 全局配置 |
| `~/.covo-agent/.env` | Provider 凭据和环境变量 |
| `.covo-agent.yaml` | 项目级覆盖配置 |
| `~/.covo-agent/sessions/` | 持久会话和生命周期 Sidecar |
| `~/.covo-agent/skills/` | 已安装及用户创建的技能 |
| `~/.covo-agent/covo-agent.log` | 异步诊断日志；按天/8 MiB 轮转，受管文件合计最多 64 MiB，默认最多保留 7 天 |
| `~/.covo-agent/profiles/` | 隔离的 Profile 数据 |

会话 SQLite 写入会先取得写锁，再分配消息序号。连接使用 5 秒忙等待超时；取得写锁失败时最多额外尝试两次，分别退避 100/200 毫秒。事务内容和失败的提交不会自动重放。提交出错会报告写入结果不确定，重试非幂等操作前应先检查持久化状态。每次建立连接（包括重连）都会启用外键约束。

真实会话数据库现带 SQLite `application_id=0x434f564f`（`COVO`）及唯一一行 `schema_version`（格式 **1**）。已有文件先只读检查，再配置 journal，并在迁移写锁内复验。外来身份、未知/损坏的版本标记或无法识别的结构会以 `ErrSessionCompatibility` 明确拒绝；不自动重置、降级、回退空库/内存库或切换只读恢复。可识别的无标记旧会话结构采用加法升级，保留扩展列/表和消息数据。可安全添加的列、小型旧 FTS 重建以及最终身份/版本标记在同一事务提交；大型旧 FTS 继续使用既有的有界启动与 LIKE 后备行为。

会话 Store 在写事务内复验身份/版本，涵盖快照替换和 prompt queue；其他实例标记升级后，后续写入会停止。破坏性格式变更必须提升格式版本并明确支持的迁移，不能把未知数据重标为当前版本。本门禁不覆盖 rollout/其他数据库、直接使用原始 `DB()` 的代码或忽略标记的旧二进制；不对每次读取热复验，也不能认证结构完全相同的无标记旧库，更不是防外部替换文件的文件系统 CAS。更换构建前应备份会话文件；拒绝准入时使用兼容构建或恢复兼容备份。

## 安全机制

可能修改文件、执行命令或影响外部系统的工具操作，会经过审批和策略层。自动化场景建议使用明确的 allow/deny 规则和沙箱配置。`--allow`/`--deny` 模式仅在 `exec` 运行时生效；交互式会话使用审批门。

```bash
covo-agent exec "运行测试并修复一个失败" \
  --sandbox workspace \
  --allow 'edit:*' \
  --allow 'bash:go test *' \
  --deny 'bash:git push*'
```

`--yolo` 只绕过普通危险操作提示，不绕过硬拒绝或已配置的当次人工检查点。只应在允许普通工具自由执行的隔离环境中使用。

### 一次性人工检查点

先启用既有的 **`exec-policy` 实验开关**（默认关闭），再在实际选中的 `policy.yaml` 或 `.covo-agent-policy.yaml` 添加原始命令前缀：

```yaml
prompt_user:
  - "git push"
  - "npm publish"
```

策略搜索顺序不变：先 home、后工作区，采用首个文件而非合并。`prompt_user` 对去除首尾空白的提交命令做字面前缀比较，路径斜杠、shell 分隔符等后缀不会使其漏匹配。它**不是 glob，也不是 shell 解析器**；空前缀、glob 写法和多行前缀会使策略加载失败。前缀可能保守地匹配更长的命令名。既有命令/工具/路径拒绝优先；命中的人工检查点优先于普通 allow、YOLO、审批 off、历史/会话/分类授权、smart 审阅和 Hook 放行。

本批覆盖 Agent 管理的 `bash` 和 `process(action="spawn")`，包含经 `InvokeTool` 的嵌套调用。不解释 shell 别名、包装器、process stdin、其他工具内嵌代码、远程命令或用户手动终端/shell escape；应为实际提交的相关前缀配置规则。这是**应用层策略，不是 OS 沙箱或防篡改的管理员策略**，策略文件和 feature 配置应另行保护。

原生 TUI 展示转义且已脱敏的命令、原始参数 SHA-256 和唯一请求 ID。独立选择器只有**仅接受本次 / 拒绝 / 取消**，默认拒绝，不保存任何授权。文本 yes、普通审批回调、模型提问/回答均不能替代确认。响应绑定当前请求和完整参数字节；取消、会话/阶段往返切换、core/Agent 替换和过期回调会使确认失效。

本批不为 headless、ACP、gateway 普通审批桥或子任务提供该能力：命中时即使有通常的自动批准设置也明确拒绝；子任务不继承父 TUI 的 requester。嵌入宿主有独立的 `SetHumanCheckpointRequester` 接口，只应连接真正由人操作、绑定请求的前端。默认不会新增任何检查点规则。

### 文件内容版本基线

应用的结构化本地文件工具现在校验逐 Agent 的字节版本，不再只记“读过这个路径”。配套 SDK 的文本读取会固定后端，在线选择/截断前记录**本次读取实际使用的原始字节**。窗口/截断读取可建立文件版本，但**不证明模型看过全文**。失败读取、目录列表及媒体/二进制分发不建立文本基线，也不会在 after-hook 重新读取文件、悄悄换成更新的字节。

覆盖已有文件、编辑、追加、移动、删除及 `apply_patch` 都在**审批之后**、同一进程的共同路径锁内复验指纹。新文件仍可无先前读取创建。内容编辑统一处理相对路径与符号链接别名；移动/删除拒绝符号链接路径和非普通文件。成功且结果已知的写入推进本 Agent 基线，移动/删除更新目标与已知缺失状态；失败或结果未知会使受影响基线失效。其他 Agent 的读取不授予本 Agent 基线，切换后端会清除旧观察。自动格式化或其他后续变更可能要求重新读取。

受保护的结构化修改明确只支持**本地普通文件**。ACP 编辑器/远程后端仍可提供读取，但这些应用修改入口会明确拒绝，而不是失败后回落磁盘；当前编辑器协议没有带版本的 CAS 写入契约。这不是 OS 沙箱或对外部进程的 CAS，也不防止任意可信插件、shell 脚本、硬链接别名、不响应取消的后端启动/IO，或其他进程在复验与修改之间更换路径。既有审批、路径和沙箱检查仍独立有效。基线不持久化，替换 Agent 或重启后须重新建立。

补丁按顺序模拟依赖操作，内部预检读取不会授予模型观察；全部预检通过后才提交，首个提交失败/取消后停止后继操作。报告保留 `status`、`phase`、`files_modified`、`files_created`、`files_deleted`，以及按顺序的 `outcomes`：`completed`、`failed`、`unknown`、`skipped`。已经开始但失败的修改保守标为 `unknown`；已完成操作不回滚，创建的父目录也可能保留。移动同时报告源删除与目标创建，不确定路径必须重读后再考虑重试。

配套 SDK 的 `FailureResultCarrier` 会把明确标记的结构化失败载荷和真实工具错误一起保留，包括取消时的部分结果进入模型历史；普通工具错误语义不变。成功文本字节观察依赖新的 SDK 读取接口。已发布 covonaut v1.1.7 既缺少这些接口，也缺少注册身份保护，因此应用现在拒绝用它初始化 Agent。绕过本应用门禁的独立 SDK/工具嵌入不能将旧版读取当作版本观察；完整流程发行前须先发布并选择配套 SDK。

### 普通压缩的发布

应用的自动、手动及溢出恢复压缩现先准备独立历史；摘要报错、nil/空/无法识别的摘要、取消和没有实际缩小均明确失败，不用错误提示替代被丢弃的会话。压缩器计数/状态只在接收候选后发布；历史 revision 变化（含 replace/restore 的 ABA）、切换会话或替换 Agent 都会拒绝候选，不猜测拼接新接受的任务。

有归属 ID 的会话会先在 SQLite 原子替换完整富消息快照，再发布内存；保存失败保留旧内存并回滚数据库修改。提交结果不确定仍明确报告未知，重试前须核对磁盘状态。成功持久化是提交点，之后取消不会让内存落后于已提交快照。普通追加保存路径不变；显式选择 truncate 引擎仍执行有意截断。本机制不改变独立记忆 flush/图片资产策略，也不把这些副作用变成分布式事务。自定义上下文引擎须支持准备/发布 API，不能静默绕过。

### 模型与模式切换

TUI/ACP 保留状态的切换会先私下准备候选实例，再发布。正在运行或有核心排队工作时拒绝切换；TUI Stop 可取消准备。模型/Provider/上下文窗口变化（或模式带来新的 prompt/工具）会估算候选的转换后消息及所选 schema，为输出和安全余量**至少预留目标窗口的 25%**；显式输出上限更大时预留更多。容量未知时保留既有 **128,000 token 配置默认值**并警告。这里使用框架启发式估算，不是各 Provider 的精确分词保证。

需要压缩时，用独立压缩器调用**旧模型**或其已配置的辅助压缩路线，最多执行三次严格缩小。摘要生成/解析失败、空摘要、取消、无进展或仍超预算都会拒绝候选，不替换旧实例的内存历史；摘要自身溢出不会递归压缩正在保留的旧会话。切换路径与应用的普通准备式压缩都拒绝“用报错提示代替被丢消息”的降级。命名的外部数据与合成边界不作为最新真人任务。仅替换精确匹配的应用生成 system prompt 基线，并保留附加说明，不猜测改写任意历史 system 消息。

宿主 prepare 回调注册的工具会纳入预检，但不会为预检试跑任意模型准备 Hook。已切换的存活实例在 Provider 边界复验实际所选模型请求，覆盖 Hook 扩展和恢复改写；超预算时明确拒绝分发。后续新输入或动态工具仍可能要求显式压缩或更大模型；独立辅助调用沿用自己的预算。

对于有归属 ID 的会话，已验证历史通过专用的**原子快照替换先落盘、后发布**，其他追加保存路径不变。新增的可空富消息字段保留重启恢复所需的 ID、类型、来源名、内容块和元数据，旧行仍可读取。写失败回滚；提交结果不确定时明确报错，不自动重放，应先核对磁盘历史再重试，不能仅凭旧实例仍在运行就认定未提交。成功提交快照是切换提交点，之后取消不会撤销。它不构成与 CLI 配置或 ACP 元数据文件之间的分布式事务。

ACP 替换后保留权限请求器及编辑器文件系统，重建失败不再提前发布新模型/模式元数据或返回成功；支持 `ContextRebuildable` 的宿主可传递服务端取消。直接在原对象上改变模型/Provider 的 `CovoAgent.Rebuild` 现在明确拒绝，嵌入宿主应改用 `AgentRuntime.ReplaceContext`。新路径依赖相邻 covonaut 的请求预览/严格压缩配套 API。由于注册身份保护已成为强制要求，保持已发布 v1.1.7 的 `GOWORK=off` 构建现在会在 Agent 初始化时拒绝运行；发行前须先发布并选择配套 SDK。

### 平台无关的 ACP 接入

`covo-agent acp` 是平台无关的 Agent 入口。按普通 covo 配置 Provider/模型，
再让 ACP 客户端启动：

```bash
covo-agent acp
# 可选：隔离状态目录并添加宿主提供的 Skills
covo-agent acp --state-dir /private/path/covo-acp --skills-dir /path/to/skills
```

客户端通过 stdio 交换按行分隔的 JSON-RPC 消息，在 `session/new`、
`session/load` 或 `session/resume` 中传入绝对工作目录 `cwd`。
标准交互不需要平台 API Token、平台身份或私有会话元数据。
进程启动、工作区准备、任务调度及平台自己的完成/审阅流程归客户端；
模型/工具执行和会话状态归 covo。

互通需要 ACP 版本及能力兼容，且**客户端允许配置 ACP Agent 可执行程序**。
实现 ACP 不等于自动进入平台写死的 Runtime 选择器。项目不内置平台专属注册、
轮询或回调服务，也不借用其他 Agent 的身份。

`covo-agent acp` 使用标准会话、任务、审批及 MCP 消息。模型文字/思考与工具进度
实时发送。失败/空输出尝试中已经发送的内容不撤回，但终态仍明确返回错误或取消，
被拒绝的尝试不会进入已接受会话历史；不要求客户端支持私有 reset/撤回扩展。
`session/load` 回放公开会话与工具历史后回复；`session/resume` 恢复但不回放，
系统提示及内部任务 DATA 不对外回放。支持标准 `configOptions` /
`session/set_config_option`，保留旧模型/模式方法。
支持控制的模型/Provider 才显示 `effort` 思考强度选项；所选值在支持时保留至
模型/模式切换、fork 和重启。OpenAI 兼容请求会实际传递推理参数，不只修改显示元数据。

`session/fork` 将富历史复制为独立会话，不重跑模型或工具，也不继承来源会话的目录/
审批授权与私有宿主上下文。`session/close` 取消并等待活动任务、保存历史后释放会话，
仍可恢复；`session/delete` 删除历史及元数据，不删除工作区文件。失败明确报告，
中断或不确定持久化结果须核对，不能自动重放任务。

new/load/resume/fork 的标准 `additionalDirectories` 通过既有路径检查授予额外工作区：
只接受绝对、已存在的目录，最多 16 个；拒绝文件系统根、HOME 及重复目录。
重新连接时替换旧客户端授权，未提供目录即清除旧授权；权限拒绝和真人检查点仍有效。

图片及内嵌资源通过类型化内容进入执行、持久化与回放，不再替换为附件占位提示。
资源链接保留为引用，不静默读取本地文件或绕过工具权限。非法/不支持的输入明确拒绝，
不声明音频支持；所选 Provider/模型也必须支持相应内容。
增量保存也保留富消息载荷，追加语义不变；ACP 关闭/重新连接使用原子完整快照替换，
避免重复追加同一段历史。支持文本和图片资源 blob，PDF 等未支持的二进制 MIME
明确拒绝。
文本 `annotations.audience` 不仅保留用于回放，也落实输入语义：
仅给用户的文本不进入模型请求或压缩；仅给 Assistant 的文本作为模型上下文，
不成为真人任务或标题输入。只有展示文本、没有模型可见内容的 Prompt 明确拒绝。
记录的工具终态在重启/fork 后保留，失败或取消的工具回放为失败，不伪装成功。
旧记录没有终态信息时保留原有回放行为，不从输出文本猜测真实执行结果。
会话索引读取/解析失败返回 JSON-RPC 错误，不回退为空列表或仅活动会话列表。

模型使用 `provider:model` 标识，跨 Provider 切换保留历史；
`covo-agent acp --list-models` 输出已配置模型，不创建会话。
`--state-dir` / `COVO_ACP_STATE_DIR` 独立控制状态目录，不改变可信 CLI Profile、
HOME 或 Provider 凭证。

客户端可通过 `_meta.covo` 传递临时宿主选项（`model`、`mode`、`systemPrompt`）；
这是可选扩展，普通客户端不依赖它。
通过标准 `mcpServers` 传入 MCP，支持 stdio/HTTP，不声明旧式 SSE；
MCP 重名或宿主连接失败明确报错，环境变量及 Header 值不写入会话元数据。
托管简报作为具名 `covo_project_context` 任务 DATA 交付，不放宽项目指令预算；
超过 **16,000 个解码后 UTF-8 字节**即拒绝，不截断关键规则。

执行失败返回 JSON-RPC 错误，取消返回 `cancelled`，恢复失败不静默新建会话。
模型调用用量包含已观察的失败/空输出尝试，并按模型归属，不冒充 Provider
实际美元账单。Prompt 用量遵循 ACP 的回合结束用量草案，模型/cache 明细保留为可选元数据，
标准 `usage_update` 以 `used` 报告当前请求（含已选择工具 Schema）的估算输入量，
以 `size` 报告配置的上下文窗口，与累计账单用量分离，并附可选估算标记；
窗口未知时不发送，估算失败记录日志。消息/思考的 `messageId` 在重启/fork 后保持稳定。
已接纳工具结果包含标准文本/图片 `content`，文件/工作目录的绝对路径 `locations`
也用于审批预览；展示不读取文件、不授予权限。已确认的本地文本修改通过标准 `diff`
发送修改链路持有的完整前后字节，保留 BOM、换行、创建时的 null 原文和删除后的空文本。
快照持久化用于一致的重启/fork 回放，不进入模型上下文，不扩充普通工具文本/offload。
二进制或最终效果未知的路径不伪造 diff，通过警告或明确失败报告说明；
部分成功的 patch 只展示已知完成的效果。
ACP 审批请求也提供这些本地修改的标准拟议 `diff`：先检查路径/工具策略，再只读规划，
一次客户端审批后独立复核规划时的所有字节版本，最后才修改（包括创建父目录）。
预览与执行复用同一原文/规划，不为展示额外读文件。拒绝、关闭审批或取消均不写入；
审批期间文件变化、新文件出现或观察基线更新都明确失败。无效规划在请求审批前失败。
拟议快照不进入历史/模型上下文，仅已确认结果持久化。
二进制路径保留普通审批，不伪造文本 diff。既有 TUI/无头审批时机不变；
版本保护修改仍仅支持本地普通文件。
仅提供单次授权；
普通 ACP 审批不能绕过 covo 权限及真人检查点限制。
排队任务保留各自的请求上下文：取消会传至活动的模型/工具执行，尚未开始且已取消的
任务会在执行前跳过。

命令列表只声明 `/compact [focus]`，复用已有原子压缩快照链路，不回显或执行新的普通任务。
历史不足时明确报告压缩没有进展，不替换原有历史。
命令只接受人类任务文本；附件和额外的 assistant-only 上下文明确拒绝，不静默丢弃。
未知斜杠命令仍作为普通 Prompt；不暴露 TUI 或审批命令。

声明 `clientCapabilities.session.compaction: {}` 的客户端接收协商后的
`compaction_update`，压缩操作 ID 稳定。每次已开始的压缩均以 `completed`、
`failed` 或 `cancelled` 结束，包括成功的无操作；终态摘要为文本块或 `null`。
其他客户端接收标准 `session_info_update`，附可选 `io.covoyage/compaction` 元数据。
成功生成的摘要及其 ID 写入原子快照，重启/fork 后 load 回放保持一致。
失败、取消或没有生成摘要的无操作不伪造回放记录，内部摘要脚手架及确认消息不展示。
暂不声明摘要流式输出；模型切换的独立候选压缩不发送这组压缩生命周期通知。

客户端明确声明 `clientCapabilities.elicitation.form: {}` 后，`ask_user` 和 `clarify`
通过绑定当前会话/工具的 `elicitation/create` 请求询问。表单保留选项说明、默认值及
原生多选；独立的可选自定义回答字段允许在建议选项之外输入自由文本。
回答严格校验，不强制转换类型。缺失/null 的表单能力、拒答、关闭表单或接受但未填写
仍使用工具声明的默认值（未声明则失败）。非法回答、传输错误和 Prompt 取消不冒充默认
答案；`ask_user` 自身设置的询问超时在父 Prompt 仍活动时可继续使用默认值。
疑似凭据类询问保守拒绝，不发送表单、不静默取默认值。
模型/模式/effort 替换保留表单回调；询问不授予工具权限，也不能满足真人检查点。

客户端明确声明 `clientCapabilities.elicitation.url: {}` 或
`clientCapabilities.elicitation.form: {}` 后，可接收 MCP 2025-11-25 服务端发起的
`elicitation/create`（`url` 与 `form` 两种模式）及 URL-required 错误（`-32042`）。
外发 `tools/call` 请求会附带不透明关联字段 `_meta["io.covoyage/callId"]`，服务端回显时
可在 stdio 或 GET 流中精确关联原调用；HTTP POST SSE 仍绑定原 POST，无法关联或存在歧义
的请求明确拒绝。GET/POST 流均可接收 `notifications/elicitation/complete`。MCP 初始化
声明标准 form 与 URL 能力，但没有交互宿主或 ACP 未协商对应模式时明确失败（不静默取默认
值，也不将凭据降级到表单）；暂不接通其他 MCP 协议版本。
MCP 服务端取消绑定原反向请求 ID，不会误取消使用相同数字 ID 的客户端请求。

`accept` 仅代表同意导航，**不代表授权完成**。只有原配置 MCP 连接发出的完成通知
才能映射为 ACP `elicitation/complete`，沿用原不透明 ACP ID，未知/重复 ID 忽略。
不自动重试原工具。可信 MCP 服务必须验证发起与完成交互的认证用户一致，
并提供不含凭据、个人数据或预授权访问的公开流程 URL。Covo 校验常见不安全 URL，
除回环开发地址外要求 HTTPS，不自行打开/预取网页或取得凭据。客户端必须展示完整
URL，征得同意后在模型无法访问的安全上下文打开。URL 接受回答中的 content 拒绝，
拒答/关闭的 content 忽略。URL 和完成句柄不持久化，URL-required 错误证据仅保留
字节数/哈希。取消、连接关闭和运行时替换不伪造完成；每个连接最多保留 64 个未完成交互。

这些 ACP 能力需要配套 SDK；未修改的已发布 SDK 明确拒绝运行，
发行前必须发布并选择配套 SDK。

本地端到端测试使用独立标准 JSON-RPC 客户端、mock LLM API 和真实 covo 二进制，
不引入平台依赖或私有元数据：

```bash
COVO_TEST_ACP_BINARY=/absolute/path/to/covo-agent \
  go test ./internal/acp -run '^TestStandardACP.*ActualProcess$' -count=1 -v
```

### Provider 错误与有界空输出恢复

原生 HTTP Provider 保留结构化状态码、错误 code/type 与 Retry-After。SDK 的统一判断同时驱动模型重试/failover 与应用恢复：明确额度/余额耗尽为终止错误，不自动换账号或 fallback；普通限流仍可暂时恢复。每模型步骤/目标链的传输恢复最多 **3 次重试、累计回退等待 60 秒**，遵守 Retry-After，不提前重试；提示等待超剩余预算时明确停止。调用方取消仍可打断等待；网络/请求超时与回退等待预算相互独立。

真正空答或只有思考的最终输出，在同一步骤最多 **2 次额外尝试**，不重放早先已执行的工具，也不将空 Assistant 尝试写入已接受历史。有效工具调用、显式内部控制响应、结构化载荷和可见文字/图片块不算空答。Provider 自身副作用可用 `RetryUnsafe` 标记，此类响应及未解决的工具残留不会重放。每次真实调用保留已观察用量，包括被拒绝/失败的输出，不估算缺失的最终 token；重试事件与已接受的会话消息保持区分。

## 可观测性

Telemetry 默认为关闭。将 covo-agent 指向任意 OTLP HTTP 后端（例如 [Langfuse](https://langfuse.com)、Jaeger、Grafana 或 OpenTelemetry Collector）：

```bash
export COVO_OTEL_ENDPOINT=https://cloud.langfuse.com/api/public/otel
# Langfuse 使用 HTTP Basic 认证：base64(publicKey:secretKey)
export COVO_OTEL_HEADERS="Authorization: Basic $(echo -n 'pk-lf-你的公钥:sk-lf-你的密钥' | base64)"
```

会话内所有行为都会以 OTel trace 导出：会话根 span 携带 `session.id` / `langfuse.session.id`，每次 LLM 调用（agent 主回合、上下文压缩、标题生成、代码审查、guardrail、辅助 provider）都会成为带 GenAI 语义约定属性的 model span（`gen_ai.request.*`、`gen_ai.prompt`、`gen_ai.completion`、`gen_ai.usage.*`、`gen_ai.response.*`），后端可据此计算 token 用量与成本。Headless、one-shot、review、后台任务与 cron 调用同样会被追踪并在退出时刷新导出。

### 只读请求观测与墙钟耗时

流健康检查区分上游无新数据与下游背压。默认上游空闲 90 秒会产生明确的终止错误并取消 Provider，不把部分生成误当作已完成的 Assistant 响应。转发某帧超过 60 秒会对该帧警告一次，但不丢弃文本、工具参数片段、usage 或终止帧；等待下游时暂停上游空闲计时。EOF、流错误和调用方取消都会释放自有健康监测 context。放弃读取时调用方必须取消 context，因为仅靠 channel 无法得知消费者已离开。

流式成本按字段合并 usage 快照，不累加重复的累计报告；每次调用在 EOF、终止错误或取消时，对实际收到的用量只结算一次，不估算未收到的最终 token。Rollout 累加器使用相同合并语义，现有价格/成本转换规则不变。Provider 和自定义中间件仍须遵守取消约定；无法强制终止忽略 context 的任意回调或 Provider 启动过程。

本地工作区还包含相邻 `covonaut` 仓库的配套修复：metrics/span 转发可取消且正确收尾。`go.mod` 仍选择已发布的 `covonaut v1.1.7`，该版本缺少这些修复及强制要求的注册身份保护。`GOWORK=off` 仍可构建，但应用会拒绝初始化 Agent，而不是宣称具备不完整的运行保护；独立发行前必须先发布并选择配套 SDK，当前工作区验证两仓协同变化。

进程内集成可通过 `lifecycle.Global().RegisterObserver` 注册 `lifecycle.Observer`，用 `UnregisterObserver` 移除。`ModelRequest` 接收仅含值类型的 `pre_model_request` / `post_model_request` 事件，覆盖每次实际 Provider 包装层调用，包括核心重试、主模型和独立辅助 Provider。关联信息包括调用实例、逻辑请求、运行、会话、Agent、回合，以及可用的组件/子 Agent ID。主模型重试共享逻辑请求 ID，并递增 attempt；独立辅助调用使用不同的逻辑请求 ID。Provider 内部的 HTTP 重试不单独可见。

事件包含模型/Provider/任务类别、流式标记、完成/失败/取消状态、脱敏错误摘要、单次尝试耗时和可用用量（包括流式部分用量），不暴露请求/响应/context 指针，也不复制 prompt 或工具正文。错误摘要沿用现有诊断脱敏器，不保证任意 Provider 错误文本都不含敏感信息。修改事件或回调 panic 不会改变操作输入、返回结果、权限或模型上下文；panic 会被记录。回调同步执行，请求后观测先于后续工具分发，且可能被并发调用，应保持轻量。这些是 Go 诊断回调，不是新增的可执行 Shell Hook 事件。

`Observer.Timing`、DEBUG 日志和 `CovoAgent.WallTiming()` 提供不重复计时的**墙钟占用分解**，并非因果关键路径。每个回合及整次核心运行分别输出摘要：整次运行从 `BeforeAgentRun` 开始，覆盖回合之间的压缩；回合从 `BeforeTurn` 开始，不统计核心运行之前的 CLI 准备或命令排队时间。重叠区间只计一次，优先级如下：

1. `approval`：权限检查回调内的时间，包括自动检查，不代表一定在等待人工。
2. `auxiliary`：压缩、标题生成、审查等辅助模型调用。
3. `model`：主 Provider 的请求尝试。
4. `tools`：整批工具阶段及其前后 Hook，扣除更高优先级的重叠时间。
5. `overhead`：其余间隙，包括未单独埋点的工作和重试退避。

这些分类之和严格等于对应作用域的测量耗时。并行工具不会逐个累加耗时，迟到的辅助调用结束也不会延长已关闭的作用域或污染下一次运行。这**不等同于**跨子 Agent 的依赖关键路径，不区分 CPU 与网络时间，也不是纯 Provider 网络延迟（流式背压可能计入）。每个活动作用域仅维护固定大小状态，只保留最近一次完成的运行/回合摘要；自行保留事件历史的集成需另设容量限制。

启用 metrics 后，`covo_agent.wall_time` 以秒记录，并仅使用 `scope`、`category`、`status` 标签。聚合时应选择一种 scope，不能把运行和回合数据相加，否则会重复统计。既有 GenAI 用量和延迟指标保持不变。

### 环境变量

| 变量 | 说明 |
| --- | --- |
| `COVO_OTEL_ENDPOINT` | 追踪用的 OTLP HTTP 端点（自动补 `/v1/traces`）。设置后同时隐含 `COVO_OTEL_ENABLED=true`。 |
| `COVO_OTEL_HEADERS` | 附加 HTTP 头，例如 `Authorization: Basic ...`。多个 header 用 `,` 或 `;` 分隔；每个 header 的 key 与 value 用 `:` 或 `=` 分隔，例如 `Authorization: Basic ..., X-Tenant: acme`。 |
| `COVO_OTEL_SERVICE_NAME` | `service.name` 资源属性（默认 `covo-agent`）。 |
| `COVO_OTEL_METRICS_ENABLED` | 选择开启 OTLP metrics（`true`/`1`）。输出 GenAI 用量/耗时计数器、单次调用成本、错误计数、独占墙钟耗时分类与进程指标。 |
| `COVO_OTEL_METRICS_ENDPOINT` | metrics 端点；默认沿用 `COVO_OTEL_ENDPOINT`。Langfuse 仅接收 trace，metrics 需指向 Collector。 |
| `COVO_OTEL_EXPORT_INTERVAL` | 周期性导出间隔（默认 `30s`）。 |
| `COVO_OTEL_ENABLED` | 旧版开关；仅设置 `COVO_OTEL_ENDPOINT` 即可启用导出。 |

> 注意：trace 会携带原始 prompt/completion 内容，这正是 token 成本分析的依据。请勿指向你不信任的观测后端。

## Claude Code 与 Codex hooks

covo-agent 兼容 [Claude Code hooks 协议](https://docs.anthropic.com/en/docs/claude-code/hooks) 与 [OpenAI Codex hooks](https://docs.openai.com/codex/hooks/) 配置格式，你在两个工具里已配置的 hooks 均可原样复用：

- 启动时加载 `~/.claude/hooks.json`（用户级）与 `<项目>/.claude/hooks.json`（项目级）；既支持 `Hooks` 数组格式，也支持 settings.json 风格的 `hooks` map 格式。
- 启动时加载 `~/.codex/hooks.json`（用户级）与 `<项目>/.codex/hooks.json`（项目级），采用 Codex 的 `{"hooks": {"Event": [{ "matcher": ..., "hooks": [{ "type": "command", ... }]}]}}` 格式（仅支持 `command` 处理器；`timeout`/`timeoutSec` 单位为秒；matcher 为 `"*"` 时匹配所有工具）。
- Codex 与 Claude Code 使用相同的驼峰事件名，两个来源的 hook 会落入同一桶并可自由混用：`PreToolUse`、`PostToolUse`、`UserPromptSubmit`、`Stop`（stop gate 已支持）与 `SessionStart`。通知类 hook 可声明为 `Async`。
- hook 通过 stdin 收到标准 JSON 载荷（`hook_event_name`、`session_id`、`cwd`、`tool_name`、`tool_input`、`tool_response`、`prompt`，以及 Codex 的 `model`、`permission_mode`——`plan`/`bypassPermissions`/`acceptEdits`——与 `source`），并在 stdout 返回决策：`approve`/`allow` 放行，`deny`/`block` 阻止操作（PreToolUse 阻止工具调用，UserPromptSubmit 中止本次运行），`ask` 按失败放行处理。
- 沿用现有的 `COVO_ACCEPT_HOOKS` 白名单与超时/熔断保护。默认 `COVO_ACCEPT_HOOKS=false` 时，hook 命令需先通过交互确认或 `COVO_ACCEPT_HOOKS=true` 加入白名单后才会执行——在此之前注册会被跳过。
- `.covo-agent-hooks.json`、Claude Code 的 `.claude/hooks.json` 与 Codex 的 `.codex/hooks.json` 均支持热重载（500ms 轮询），策略变更无需重启生效。

| 变量 | 说明 |
| --- | --- |
| `COVO_CLAUDE_HOOKS_DISABLED` | 设为 `true` 跳过加载 Claude Code hooks。 |
| `COVO_CLAUDE_HOOKS_PATH` | 额外 hooks 文件，冒号分隔，在用户/项目文件之后加载。 |
| `COVO_CODEX_HOOKS_DISABLED` | 设为 `true` 跳过加载 Codex hooks。 |
| `COVO_CODEX_HOOKS_PATH` | 额外 hooks 文件，冒号分隔，在用户/项目文件之后加载。 |

### 可选的 Hook 内容绑定

在命令处理器中添加 covo-agent 扩展字段 `content_paths`，可将授权绑定到指定脚本文件或受管目录。项目、Claude Code 与 Codex 格式及热重载均支持。例如 `.covo-agent-hooks.json`：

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

- 相对路径以工作区为基准，不以 hooks 配置文件目录为基准；也支持绝对路径。内容绑定命令在已批准的工作区目录运行。请显式声明希望覆盖的脚本及依赖，系统不会推断任意 Shell 命令的依赖。
- 既有的命令白名单**不会**自动批准声明的内容。可通过 `COVO_ACCEPT_HOOKS=true` 在注册/重载时明确批准当前内容，嵌入宿主也可先调用 `ShellHookManager.ApproveHook(spec)` 再注册。授权保存在 `hook-trust.json`，绑定工作区、事件、matcher、命令、异步/超时设置与声明路径。启用后删除 `content_paths` 不能退回旧命令白名单；主动取消绑定需用不带内容声明的规格调用 `ApproveHook`。
- 每次启动前都会在 Hook 超时预算内重新检查内容 SHA-256、名称和权限。内容变更、文件缺失、符号链接根/条目、特殊文件、读取失败或信任状态不可用均会拒绝启动。同步校验失败会阻止触发操作，且不会触发 fail-open 熔断跳过；异步失败会记录警告但不取消父任务。加载/重载阶段发现的未授权 Hook 会被跳过并记录警告。
- 每次校验最多接受 64 个声明路径、4,096 个文件/目录条目，以及合计 64 MiB 文件数据。不允许声明整个工作区或文件系统根目录。缓存和生成文件也包含在校验内，建议精确声明脚本与依赖，而非虚拟环境或 Hook 自身会写入的目录。

从未启用 `content_paths` 的工作区/事件/命令保持原有命令授权行为。同步处理器还支持可选的 `on_failure: "continue" | "block"`（嵌套格式支持 `onFailure`，默认 `"continue"`）：设为 `"block"` 时，执行失败、超时或非法 JSON 输出均按 fail-closed 阻断且不因熔断器跳过，`PostToolUse` 失败时扣留工具结果（含多模态内容块）。同事件多个同步 Hook 按顺序串联执行直至出现阻断并合并非空 `context`。`spawn` 子 Agent 关闭时跳过仅属于根会话的 `SessionEnd` Hook 与会话结束 Curator 流水线。这是可选的启动前完整性检查，不是沙箱或不可变执行快照：未声明的解释器/依赖，以及校验后的并发修改，不在其保证范围内。

## 外部代理委托

covo-agent 可以通过 `external_agent` 工具，将独立、自包含的任务委托给以独立进程运行的外部编程代理。支持的 Provider：

- **Claude Code** —— 通过其 `stream-json` 控制协议驱动，与官方 [Claude Agent SDK](https://code.claude.com/docs/en/agent-sdk/overview) 使用的传输层相同：Provider 执行 `initialize` 握手、通过 stdin 流式发送提示词、应答 `can_use_tool` 权限控制请求（自动放行只读工具，拒绝一切未明确允许的操作）、在取消时发送 `interrupt`，并收集最终的 `result` 消息。需要 Claude Code `>= 2.0.0`（通过 `claude --version` 校验）。
- **OpenAI Codex** —— 通过其 `app-server` 协议（`codex app-server --stdio`）驱动，与官方 [Codex SDK](https://developers.openai.com/codex/app-server) 和 VS Code 扩展使用的 JSON-RPC-over-stdio 传输层相同：Provider 执行 `initialize` → `initialized` 握手、创建 `ephemeral` 线程、运行一个 `turn`、无人值守地应答审批服务器请求（命令/文件审批默认拒绝——在 `permission_mode: bypassPermissions` 下允许——权限升级与用户输入提示一律拒绝）、在取消时发送 `turn/interrupt`，并返回 `phase: "final_answer"` 的消息（回退到最新的无 phase 代理消息）。需要 Codex `>= 0.136.0`（通过 `codex --version` 校验）。
- **opencode** —— `opencode run`。

不安装任何产品 SDK；每个 Provider 直接驱动产品自己的 CLI（也就是那些 SDK 底层包装的同一个二进制）。由于外部代理无法看到当前对话，任务必须完全自包含。`permission_mode`（`default`/`acceptEdits`/`plan`/`bypassPermissions`）适用于 Claude 和 Codex；`allowed_tools`/`disallowed_tools`/`max_turns` 为 Claude 专属；`model` 适用于 Claude 和 Codex。

每个 Provider 只有在对应 CLI 二进制已安装、已登录并在 `PATH` 上时才可用。`COVO_EXTERNAL_AGENTS` 控制暴露哪些 Provider：

| 值 | 效果 |
| --- | --- |
| `all`（默认） | 注册所有已知 Provider（Claude Code、Codex、opencode）。 |
| `claude,codex` | 只注册列出的 Provider（逗号分隔）。 |
| `off` / `none` | 禁用委托；`external_agent` 工具不暴露。 |

## 故障排查

检查环境和配置：

```bash
covo-agent doctor
covo-agent doctor --fix
```

检查内容包括：

- Home、配置、凭据、会话和技能目录；
- Provider Key 和模型配置；
- Git 与浏览器可用性；
- 终端颜色、剪贴板、Multiplexer 和键盘能力。

交互模式下的告警会写入 `~/.covo-agent/covo-agent.log`，避免破坏 Alternate Screen TUI。交互、ACP 与 MCP 服务端日志使用 256 条容量的异步队列，每次接受的写入最多 64 KiB，排队载荷最多占 16 MiB，另有一条正在写入的记录。队列满或记录超限会明确返回丢弃错误；可写入时会输出累计丢弃统计，退出时也会向 stderr 报告丢弃或磁盘错误。退出最多等待 2 秒排空普通诊断日志，超时会报错，不会宣称已成功刷盘。

日志在本地午夜或达到 8 MiB 时轮转。首个日期归档使用 `covo-agent-YYYY-MM-DD.log`，同日额外分段带数字后缀。使用同一目录的协作写入者通过文件锁协调，并重新打开已轮转的句柄。受管当前/归档文件每个最多 8 MiB，合计最多 64 MiB；已有超大文件保留其最新尾部。空间不足时删除最旧归档，不清理无关文件。`logging.retain_days` 或 `COVO_LOG_RETAIN_DAYS` 可调整默认 7 天的时间窗口，但字节限额仍然生效。

### Rollout 增量持久化

启用 `COVO_ROLLOUT=true` 后，完整模型请求/响应、工具结果与子 Agent 关联会逐条提交到有序 SQLite 事件日志，不再把已完成回合及请求快照累积在运行中的 Recorder 内存里。`Get`、重放和导出时重建完整历史，旧版快照记录仍可读取。显式读取/导出全部历史仍需要与历史大小相应的内存。采集受可配置存储限额约束（`COVO_ROLLOUT_MAX_PAYLOAD_BYTES` 默认单字段/内容块 **64 MiB**，`COVO_ROLLOUT_MAX_BYTES` 默认根与子 Rollout 共享 **256 MiB**）：超限或配额耗尽的负载替换为包含 SHA-256 与字节数的省略标记，同时保留回合/工具/子 Agent 生命周期骨架并记录 `completion_status=closed_with_partial_payloads`。

Rollout/审计数据**不使用**允许丢弃的诊断队列，也不受普通日志清理限额影响。持久化失败会阻止后续模型请求并保留未提交事件；最多缓冲 64 个待写事件，达到限额后让生产者反压等待，不淘汰数据。按序号重试是幂等的，提交结果不确定时也不会重复追加。后续用户请求会先尝试有界补写，嵌入宿主也可调用 `Recorder.Flush`。存储恢复前，待写数据仍只在内存中，因此报错不能保证进程退出或断电后仍可恢复。

启用 Rollout 时，存储初始化失败会直接报错，不再降级为无限增长的内存追踪。中断/取消的运行会尝试独立且有界的持久化，流式调用也会在交互记录成功后才报告成功结束。独立调用 `NewRecorder` 且不提供 `Store` 的宿主，仍可显式使用旧的内存模式。

### 生成输出与观察到的会话历史

推理的 `Response` 仍表示生成输出，包含失败/部分输出，不能据此认定已被会话接收。独立的 `history` 修订流会在消息进入 SDK 状态后，以及运行、回合和模型调用边界观察实际状态。因此，模型后置 Hook 改写、禁止保存的响应、消息写入被拒绝、工具输出替换、上下文压缩和切换会话，都不会覆盖原始推理输出。修订按位置替换后缀，保留旧版本和顺序，不通过相同文本猜测推理来源；存在的原生消息 ID、内容块和元数据会一并保留。

`Rollout.ObservedHistory()` 可重建最新观察状态；旧记录缺少观察信息时表示**未知**，而不是“所有生成结果都已被接受”。日志恢复、整份快照保存、导出/导入与 trace reduction 均保留修订。缩减后的 trace 在独立 `histories` 字段标记 `observed_state_not_disk_verified`：观察到 SDK 状态**不等于**会话数据库已成功保存，也不保证捕获观察点之间所有短暂的直接状态修改。既有 replay 仍是推理级重放，不作为已接收历史的重建器。

逻辑 provider 分发请求会在模型准备 Hook 完成后、调用 provider 包装栈之前脱离可变对象，因此后续请求/schema 变更不会改写记录的 prompt；这不是网络报文抓取。Trajectory 中的用户条目只在 SDK 接收最终消息后记录，覆盖排队/Steering 输入，并继续强制脱敏。被 `UserPromptSubmit` 拒绝或在消息写入时被拒绝的输入不会产生 prompt 条目。Rollout 保持现有逐字记录策略。

### MCP 原生证据

启用 `COVO_ROLLOUT=true` 时，MCP 调用会在独立的 `mcp_evidence` 中记录关联的准入/结束事件。准入记录 SDK 原始调用者的 ID、名称、参数字节，嵌套分发身份，实际远端参数，以及获准的连接身份、目录版本和本地参数契约。桥接审阅仍绑定同一契约。直接 MCP、经审阅的 `tool_call` 和 Code Mode 宿主委托共用该路径，不会绕过权限、schema 审阅或 Plan 模式。

结束事件保留 MCP 客户端返回的未展平结果值，包括 `structuredContent`、图片/资源块、`_meta`，以及可获得的原生 RPC 错误值。不从会话文本反查证据，因此移除历史、上下文压缩、结果缩短或稍后更换目录/连接不会改写证据。这不是完整网络抓包：不复原 HTTP headers、外层 JSON-RPC 信封或工具列表解析时已丢弃的未知字段；契约记录的是本地获准目录投影。模型可见的结果格式保持不变。

每项 payload（原始/分发参数、实际参数、契约、结果或错误）的**原始字节保留上限为 1 MiB**。限额内使用 JSON base64 编码保持字节不变；超限只保留 SHA-256、字节数和明确的省略原因，不把部分 JSON 当作完整证据。此限制约束保留的证据，不约束既有传输层的响应分配或整个 trace 的大小。证据遵循 Rollout **本地逐字记录策略**，可能含调用中的敏感内容，并会随显式 trace 导出一起导出。不读取/复制连接 headers、环境变量或认证配置，但调用参数/结果本身仍可能包含敏感值；没有新增外发渠道，未启用 Rollout 时不产生证据记录。

准入证据必须先落盘，随后才调用客户端。分发后的持久化失败会明确提示远端**可能已经执行完成**、不可自动重试，并沿用 Rollout 失败策略暂停后续模型工作。补写证据不会重新执行远端操作。缺少结束事件表示**结果未知**，而不是“肯定未执行”；收到 MCP 返回值（包括 `isError`）也不等于成功或安全认证。日志恢复、整份快照保存、导出/导入和 trace reduction 均保留独立证据。

## 开发

构建前，请确保工作区中存在 `go.mod` 声明的本地模块路径。

```bash
go build ./...
go test ./...
go vet ./...
```

修改后构建可执行文件：

```bash
go build -o bin/covo-agent ./cmd/covo-agent
```

提交修改前，请运行上面的构建、测试和检查命令，并重新生成可执行文件。

## 许可证

本项目采用 [GNU Affero General Public License v3.0](LICENSE)（`AGPL-3.0`）。
