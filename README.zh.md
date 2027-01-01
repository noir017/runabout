# runabout

> 一个小巧的、自托管的 MCP 网关，让 Agent 能够受控地访问 Linux 服务器。

[English](README.md) · [中文](README.zh.md)

runabout 将 Linux 服务器变成一个 **远程 MCP 端点**，让 ChatGPT、Claude Code 等 Agent 可以通过 HTTPS 使用它。它将 Streamable HTTP、OAuth 2.1、精简的工具集合、命令策略、路径保护、确认令牌和审计日志整合在一个自托管二进制程序中。

它的目标非常简单：**让 Agent 能够操作服务器，同时又不把整个服务器变成一个不受控制的 Shell。**

```text
ChatGPT / Claude Code / 其他 MCP 客户端
                    │
                    │ HTTPS + OAuth 2.1
                    ▼
              反向代理 / Tunnel
                    │
                    ▼
                 runabout
          ┌─────────┼─────────┐
          │  策略   │  审计   │
          └─────────┼─────────┘
                    │
                    ▼
                 Linux 主机
```

## 为什么选择 runabout？

大多数远程 MCP Server 暴露的是某个应用的 API，而 runabout 暴露的是**机器本身**，但接口被刻意限制在一个很小的范围内。

典型用途：

- **服务器运维** — 查看服务、日志、进程、软件包、网络状态和系统配置。
- **开发** — 查看代码仓库、搜索代码、编辑文件、运行测试和构建项目。
- **部署** — 拉取代码、构建镜像、重启服务以及排查部署失败。
- **家庭实验室 / 自托管** — 通过 Agent 操作 Docker 主机、NAS、VPS 或其他 Linux 服务器。
- **聊天式服务器管理** — 将 ChatGPT 连接到私有服务器，而不需要直接把 SSH 暴露到公网。

最重要的安全边界是进程身份。如果 runabout 以 `root` 运行，Agent 实际上就拥有 root 权限。建议使用专用用户、容器、明确的文件系统挂载以及范围尽可能小的 sudo 规则。

## 核心工具

默认 MCP 工具面板限制为 **8 个工具**；配了 `fleet.hosts` 才会加上 `servers`。`write`、`list_dir` 和 `shell_list` 在源码中仍保留实现，但默认不会出现在 MCP 工具列表中。

| 工具 | 用途 |
|---|---|
| `shell` | 在配置的环境中执行 Bash 命令，支持前台和后台任务。 |
| `shell_output` | 读取后台任务捕获的 stdout/stderr。 |
| `shell_kill` | 向后台任务发送信号并终止任务。 |
| `servers` | 配了机群时：查看一台或全部机器的负载、内存、根分区、容器和失败的 systemd 单元。 |
| `read` | 读取一个文件，或一次读多个文件、多段；提供行号并限制输出大小。 |
| `edit` | 把文件里一段原文换成新文本（str_replace 式）；`old_string` 留空则新建文件。 |
| `apply_patch` | 使用精确的上下文补丁一次改多处或多个文件，而不是整体覆盖文件。 |
| `search` | 使用正则表达式搜索文件内容。 |
| `glob` | 根据 glob 模式查找文件，并限制结果数量。 |

这种拆分是有意设计的：

- `shell` 处理本质上以命令为主的操作。输出（stdout 与 stderr 合计）在 `tools.shell.max_output_bytes`（默认 16000 字节）以内原样返回；超过时完整输出自动落盘到本机 `/tmp/runabout-output/`（单文件上限 `tools.shell.max_spill_bytes`，默认 10 MiB，设 `0` 关闭），返回头尾和文件路径，头尾合计仍给到 `max_output_bytes`，其余用 `read` / `search` 查；想少返回一些就设 `tools.shell.preview_bytes`；没能落盘，或凭据用不了本机、读不到落盘文件（例如纯远端网关）而不落盘时，不看 `preview_bytes`，头尾给足 `max_output_bytes`。落盘文件再大也能用 `read` 带 `offset`/`limit` 分段读，任务还在跑时不会被清理。前台命令超时时，`tools.shell.background_on_timeout`（默认开启）会自动把它转成后台进程继续跑（后台槽位已满时才杀掉），并返回 8 位十六进制 `process_id`（支持写唯一前缀）；转后台的进程与 `run_in_background=true` 一样不受 `max_timeout` 限制。调用方另有能在后台跑命令、跑完再唤醒它的服务时，用 `tools.shell.long_job_hint` 一句话写明：`shell` 说明里关于长命令的那条、后台启动与超时转后台的返回都会改为指向它，`run_in_background` 只留给本轮里边跑边看输出的情况。
- `shell_output` + `shell_kill` 补全长任务的生命周期管理；`shell_output` 带 `only_new=true` 与 `wait_ms` 时，一旦有新输出（短暂稳定后）就会提前返回，不必等满整个等待时间。单次最长等 `tools.shell.max_timeout`，和前台命令的上限相同；等待中客户端断开或取消，任务照常运行，没给出去的输出下次 `only_new` 还能读到。两者都只看得到凭据有权访问的机器上的任务（`allowed_targets`）。对远端机器，`shell_kill`、超时和客户端断开都会到那台机器上终止命令，不只是断开 ssh；没能确认时会写明可能还在运行，并给出远端进程号。超时前一直没连上的命令按"没有执行"返回，不转成后台任务。
- `read` 可以给单个 `path`（配 `offset`/`limit`），也可以给 `files`：最多 20 段 `{path, offset, limit}`，同一个文件可以出现多次。每段走和单个读取相同的路径策略与审计，某段失败不影响其他段；合计受 `tools.fs.max_output_bytes` 约束，没给全的会列成可以直接照抄的 `files` 参数。图片只能用 `path` 单独读。远端机器上一批不论几段都只连两次 ssh，有文件找不到时再多一次去找名字相近的。
- `read` + `edit` / `apply_patch` 提供比无限制写文件更安全的编辑流程：`edit` 贴合多数非 OpenAI 模型的训练格式，`apply_patch` 覆盖多处、多文件、重命名和删除的原子改动。
- `search` + `glob` 提供代码库导航，无需额外增加目录列举工具。

```text
发现 → 检查 → 编辑 → 执行 → 观察
 │      │      │      │      │
 glob   read   edit   shell  output
 search        patch
```

### 图片读取与可选只读查询

以下能力在单机模式与机群模式下均生效：

- **图片读取（`read`）**：读图时会在长边超过 `image_max_edge`（默认 1568px）或处理后体积超过 `max_image_bytes`（默认 1.5 MiB）时自动缩小并转成 JPEG，返回文字里同时给出原尺寸和处理后尺寸。图片按文件头 magic 判定，不看扩展名；原始文件上限是 `max_image_source_bytes`（默认 32MB），不套用 `max_read_bytes`；`max_image_pixels` 和 `max_image_concurrency` 分别限制解码像素数和并发张数。
- **视觉描述（`tools.fs.vision`，默认关闭）**：客户端看不到 MCP 图片块时，`read` 会再附一段文字说明。接口需兼容 OpenAI 的 `/chat/completions`，API key 只从 `api_key_env` 指定的环境变量读取。
- **按需临时图片链接（`tools.fs.image_url`，默认关闭）**：开启后 `read` 多一个 `image_url` 参数（默认 `false`）。不传时照常返回 MCP 图片块，只在末尾多一句提示；传 `image_url=true` 时不再返回图片块，改为把处理后的图片放进内存，返回 `<server.base_url>/media/<token>` 下载链接（默认 5 分钟有效），给无法直接展示 MCP 图片的客户端下载到本地查看。`/media/` 不走 OAuth，靠 256-bit 随机 token 加短有效期保护，请求日志里 token 会被抹掉；`server.base_url` 必须是客户端能访问到的地址，例如 `https://mcp.example.com`。
- **只读查询工具 `query`（`tools.query.enabled`，默认关闭）**：只执行白名单内的只读命令（`ls`、`cat`、`grep`、`journalctl`、`systemctl status`、`docker ps` 等），不会触发确认；选项、子命令和 `find` 谓词都按允许列表校验，无法证明只读的命令会被拒绝并提示改用 `shell`。

## 机群模式

默认只操作 runabout 所在的机器。配置 `fleet` 段后，同一个入口可以经 SSH 操作多台机器：

```yaml
fleet:
  # 可选：纯远端网关模式（不暴露本机）
  # expose_local: false
  # default_target: "web1"
  # 可选：自定义本机在 target 里的名字（local 仍作为别名）
  # local_name: "box"
  # local_desc: "开发机"
  ssh_command: ["ssh", "-o", "BatchMode=yes"]
  probe_timeout: 10s
  approval_check: ""        # 可选：退出码 0 表示这台机器当前已授权
  hosts:
    - name: web1
      desc: 对外服务宿主
      workdir: /srv/app     # 可选；不写就是远端登录用户的家目录
    - name: nas
      desc: 家庭 NAS
      approval: true
```

每台机器可以配 `workdir`，相对路径按它解析；不配就是远端登录用户的家目录。配了 `hosts` 之后会加上 `servers`，`shell`、`read`、`search`、`glob`、`edit`、`apply_patch` 以及启用后的 `query` 都会多一个 `target` 参数，enum 列出全部机器名和本机（若暴露）；不配时没有 `target`，行为和单机版有两处有意差异：`shell` 的 `structuredContent` 不再重复放 stdout 和 stderr；`read`、`search`、`glob` 补全了只读 annotations。

`servers` 会并行探测所有机器（默认并发上限 4、按主机去重，在线结果缓存 30 秒、失败结果短缓存 5 秒），带 `target` 时返回单台详细快照。

**纯远端网关模式**：把 `fleet.expose_local` 设为 `false`（要求 `fleet.hosts` 至少配置一台远端机）。本机不会出现在 `target` 枚举和 `servers` 列表中，也不依赖本机 Bash。可配合 `fleet.default_target` 指定默认远端机；留空则每次调用必须显式传 `target`。

**自定义本机名**：本机在 `target` 里默认叫 `local`。runabout 直接装在某台机器上、而客户端原来是经 SSH 操作这台机器时，可以用 `local_name` 沿用原来的名字（`local_desc` 是它在 `servers` 里的说明），客户端写的 `target` 不用改；`local` 仍作为本机的别名被接受，配置里写 `local` 的地方（`default_target`、`allowed_targets`、`target_deny_paths`、扩展的 `target`）也一样。

远端读写文件的每一步以 `tools.shell.default_timeout` 为限，机器卡住时会报错返回，不会一直挂着。`ssh_command` 保持默认值时自动加上断线检测（`ServerAliveInterval=30`、`ServerAliveCountMax=4`），自己定制过的原样使用。没有默认加 `ConnectTimeout`：它对 `ProxyCommand` 也计时，审批卡在那里的机器会还没批就断开。

标了 `approval: true` 的机器只有在 `approval_check` 退出 0 时才探测，否则跳过探测并显示"未探测"。runabout 不实现审批，审批由 SSH 层阻塞等待。

写文件要么整份写成，要么原文件不变，本机和远端都是：新内容先写进同目录的临时文件，核对无误再改名换上去，断线或磁盘写满都不会损坏原文件。inode 会变；没法这样替换的文件（被单独挂进容器、有硬链接、保不住属主或权限、所在目录不可写）会拒绝并说明原因。文件在读取之后被别人改过也会拒绝写入。多文件补丁写到一半断线无法回滚，结果里会列出已写入和未写入的文件。远端路径黑名单按解开软链之后的真实位置再查一遍；没有 `readlink` 的机器上 `read` 只能按写法匹配。

## 上游 MCP 透传

可选的 `upstreams` 列表让一个 runabout 端点代管其他 MCP 服务，**默认关闭**（空列表）。每项把上游的一组工具以 `<prefix>_<工具名>` 暴露出去；runabout 不解释上游的业务语义。

```yaml
upstreams:
  - name: example                      # 唯一，用于日志与报错
    url: "http://127.0.0.1:8790/mcp"   # MCP Streamable HTTP 端点
    token_env: "EXAMPLE_MCP_TOKEN"     # Bearer 令牌的环境变量名；留空表示不带鉴权
    prefix: "ex"                       # 对外工具名为 ex_<工具名>
    tools: ["list_items", "read_item"] # 必填白名单
    tool_annotations:                  # 可选：按工具覆写 MCP annotations
      list_items:
        title: "列出条目"
        read_only: true
        destructive: false
        idempotent: true               # 遇连接重置/EOF/SSE 超时自动重发一次
        open_world: false
    refresh_interval: 10m              # 默认 10m
    timeout: 60s                       # 默认 60s
    max_output_bytes: 100000           # 单次返回的上限，默认 100000（见下文）
    instructions: false                # 是否把上游 initialize 的说明追加到 runabout 的说明里

  - name: local                        # stdio 上游
    command: ["node", "/opt/example/server.mjs"]
    env: {EXAMPLE_MODE: "readonly"}    # 字面值；继承哪些变量见下文
    workdir: "/opt/example"
    prefix: "lo"
    tools: ["search"]
```

- 每项必须在 `url` 与 `command` 中二选一；同时配置或都不配置都会在启动时被拒绝。
- HTTP 上游走 Streamable HTTP；`token_env` 指向存放 Bearer 令牌的环境变量，令牌在每次请求时读取，配置文件里不写明文凭据。
- stdio 上游在启动时拉起子进程，在一条 stdin/stdout 上使用按行分隔的 JSON-RPC；请求并发多路复用，按 id 匹配响应。子进程环境只有 `PATH`、`HOME`、`LANG` 加上 `env` 里的字面值，不继承 runabout 的其他环境变量；`workdir` 必须是绝对路径。stderr 按行写进 runabout 日志，过长的行会截断。
- 子进程退出时，在飞请求立即失败；之后按既有的重试退避重启，重启后重新 initialize 再服务调用。关停时先关 stdin，最多等几秒让在飞请求处理完，超时再 kill 进程组。
- `tool_annotations` 可按白名单工具覆写 MCP `ToolAnnotations`（只覆盖显式填写的字段）；标了 `idempotent: true` 的工具在调用遇到连接重置、EOF 或 SSE 超时时会自动重发一次。
- `instructions: true` 时，把上游 `initialize` 结果里的 `instructions` 追加到 runabout 自己的说明后面，段头写明上游名与工具名前缀（工具名为 `<prefix>_<原名>`）。还没连上的上游跳过；每段上限 40 KiB，超长时附截断提示并记录警告。
- 启动后在后台立即拉取工具列表，之后按 `refresh_interval` 定期刷新；描述、标题与 `inputSchema` 都来自上游。
- 只暴露白名单内的工具。对外工具集合由配置固定，上游宕机时 `tools/list` 仍然稳定。
- 工具定义有体积上限：`tools/list` 单页 4 MiB、所有分页累计 32 MiB；每个工具的 name、title、description 和 `inputSchema` 在解码时立即检查（128 B / 1 KiB / 64 KiB / 256 KiB）。白名单内的工具超限时只跳过本次刷新：沿用上一版定义（没有上一版则用占位定义），其余工具照常更新，每个坏工具只记一条 warn，不会让整次刷新失败。
- `tools/call` 原样转发，上游结果原样返回，包括 runabout 不认识的内容块与字段。
- 单次返回超过 `max_output_bytes`（默认 100000 字节，图片和音频不算）时，完整内容按 `shell` 的同一套规则落盘，只返回头尾共 `tools.shell.preview_bytes` 字节（默认与 `tools.shell.max_output_bytes` 相同）和文件路径；`structuredContent` 之类放不下的字段整个去掉，另存一份并说明。调用方读不到本机文件、或关了落盘时，头尾给足上限。
- `max_output_bytes` 是新字段，旧版本遇到会启动失败：先换新版再加，回退前先删掉它。不写就用默认值。
- 上游不可达只让对应工具返回错误，不影响 runabout 自身的工具。没拿到结果时，报错会写明请求有没有发出去：没发出的可以重试，已发出的可能已经执行，要先查结果。
- 透传调用和其他工具一样进审计日志，工具名为加了前缀后的名字。

## 项目 MCP 代理

`project_mcp`（`project_mcp.enabled`，默认关闭）让客户端按工作目录调用项目自己 `.mcp.json` 里声明的 MCP 服务，适合各项目各用一套服务和令牌、不想全部挂进 `upstreams` 的情况。对外只多这一个工具，靠 `action` 分发：`servers` 列服务、`list` 列工具（不带 `query` 时先附上该服务握手时给出的使用说明，上限 40 KiB；可按 `query` 过滤）、`schema` 看单个工具的参数、`call` 调用。

```yaml
project_mcp:
  enabled: true
  allowed_roots: ["/srv/projects"]   # 只读这些目录树下的 .mcp.json；启用时必填
  allow_stdio: false                 # 是否允许启动 .mcp.json 里的 stdio 服务
  idle_ttl: 15m                      # 空闲连接回收时间
  timeout: 60s                       # 单次请求超时
  max_output_bytes: 100000           # 单次返回的上限，规则同 upstreams；也是先换新版再加
```

- 从 `workdir` 往上找 `.mcp.json`，到 git 根目录或白名单根目录为止；符号链接解析后仍须落在白名单内。只读 runabout 所在机器上的文件，凭据不能使用本机（`expose_local: false` 或不在 target 白名单）时整个工具拒绝调用。
- 支持 Streamable HTTP（含 `headers`）和 stdio（`command`/`args`/`env`/`cwd`）。值里的 `${VAR}`、`${VAR:-默认值}` 从 runabout 进程环境展开，`tools.shell.env_strip_prefixes` 前缀的变量不展开。
- 连接按服务缓存，`.mcp.json` 里它的配置一改，下次调用就重建，改令牌不用重启；正在跑的调用不受影响。
- stdio 服务启动前，命令行按 shell 的同一套规则检查：deny 级直接拒绝，confirm 级返回一次性 `confirm_token`，用户同意后原样重发并带上令牌才启动。`env` 不参与检查，也不进审计，但改了它令牌就作废。
- 令牌只在 runabout 内存里，`servers` 只显示服务名、传输方式和脱敏后的地址。

## 安全模型

runabout 不是沙箱，而是**包在真实 Linux 进程外层的策略与访问控制层**，设计运行在反向代理或 Tunnel 后面，而不是直接把普通 HTTP 暴露到公网。

安全措施分为七个层次：

1. **边缘 HTTPS** — TLS 由 Cloudflare Tunnel、Nginx、Caddy 或其他入口层负责终止。
2. **OAuth 2.1 + PKCE 与 Bearer 认证** — 远程客户端通过内置授权服务器认证（支持 RFC 7591 动态注册、授权码 + PKCE、本地签发与令牌轮换），自动化场景也支持静态 Bearer 令牌。登录失败按用户名加来源限速：错满 5 次后，等待从 1 秒起逐次翻倍，最长 5 分钟。`server.trust_proxy` 打开时（默认）来源取自 `CF-Connecting-IP` / `X-Forwarded-For`；前面没有反代、客户端直连时要关掉，否则它们可以自己伪造这些头。
3. **进程身份与 OS / 容器权限** — 命令以运行 runabout 的 Unix 用户身份执行，操作系统和容器边界始终是最终防线。
4. **Shell 策略** — 拒绝危险命令模式，或要求确认后执行。
5. **路径保护** — 文件工具限制敏感路径的读取和写入（软链按真实位置算，远端也是）。`server.data_dir`、配置文件及其备份（`<配置文件>.*`、`<配置文件>~`）、同目录的 `.env*` 以及 `/proc/*/environ` 始终在内。
6. **确认令牌** — 高风险操作通过一次性确认令牌显式放行。令牌绑定那一次调用：命令、工作目录、目标机器、`env` 和 `stdin`。给 agent 的规则是：先说明后果，用户同意后再带令牌重发；没人可问时不自己确认，换成范围更小的命令，或者不做并说明。
7. **审计日志** — 将工具调用与策略判定记录为 JSONL 供事后排查。每次工具调用恰好一条 `tool_call`，被客户端断开（`client_gone`）、取消（`canceled`）、停机（`shutdown`）打断的，和崩溃时没跑完的（`interrupted`，下次启动时补写）也有。记的是实际落到的机器或上游；后台任务结束时另记一条 `process_end`。参数超过 `audit.max_args` 时保留开头、结尾和整体的 SHA-256；`audit.log_args: false` 时不写命令原文，只留长度、策略记录里的命令 SHA-256 和报错首行。

启用上游透传后还有三条边界需要注意：

- 所有透传工具共用 `token_env` 指定的一把上游令牌。runabout 不按调用方或工具拆分该令牌，上游工具也**不受** `auth.static_tokens[].allowed_targets` 与 `auth.client_policies` 约束。
- 上游的 `annotations` 默认原样透传，也可通过 `tool_annotations` 按工具覆写（如给未声明 annotations 的只读工具补 `read_only: true`）。runabout 不校验 `readOnlyHint`，也不对上游调用套用自己的 shell 与路径策略；真正的权限边界在上游。
- stdio 上游以 runabout 的 OS 权限运行子进程。runabout 只收窄它的环境变量（`PATH`、`HOME`、`LANG` 加 `env`），并不构成沙箱。

不要把 runabout 的策略当成 Linux 权限的替代品。**除非你明确希望赋予 Agent root 权限，否则不要以 root 身份运行 runabout。**

## 环境要求

- **Linux**
- 从源码构建需 Go **1.26+**
- 供 ChatGPT 等远程 MCP 客户端访问的公网 **HTTPS** Origin
- 建议前置反向代理或 Tunnel；runabout 本身默认仅在回环地址监听普通 HTTP

## 快速开始

### 构建

```bash
make build          # 构建 bin/runabout
make test           # 单元测试 + E2E 测试
make docker         # 构建完整版 Debian-slim 镜像
make docker-gateway # 构建极简 Alpine 网关镜像
```

二进制输出在 `bin/runabout`。

### 配置认证

```bash
cp configs/config.example.yaml configs/config.yaml
./bin/runabout hash-password
```

将生成的 bcrypt 哈希填入 `auth.users[0].password_hash`，并设置公网 Origin（不要带结尾的 `/`）：

```yaml
server:
  base_url: "https://runabout.example.com"
```

`server.base_url` 必须与 MCP 客户端实际使用的公网地址完全一致；OAuth 元数据和重定向校验都依赖它。

### 启动

```bash
./bin/runabout serve -c configs/config.yaml
```

默认监听 `127.0.0.1:8484`。根路径（`https://your.domain/`）提供包含连接信息的简短 Landing Page，MCP 端点为 `https://your.domain/mcp`。

## 公网 HTTPS 暴露

将 runabout 保持在私网内，由 Tunnel 或反向代理终止 TLS。

### Cloudflare Tunnel

```bash
cloudflared tunnel --url http://127.0.0.1:8484
```

将公网域名转发到 `http://127.0.0.1:8484`，并把该 HTTPS 地址填到 `server.base_url`。

### Nginx

```nginx
location / {
    proxy_pass http://127.0.0.1:8484;
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_buffering off;
    proxy_read_timeout 3600s;
}
```

关闭 `proxy_buffering` 并设置较长的 `proxy_read_timeout`，对 Streamable HTTP、SSE 保活和长耗时命令都很重要。

## Docker 部署

仓库内置基于 Debian-slim 的完整版 Docker Compose 部署（包含常用运维/开发工具，支持 amd64 和 arm64）：

```bash
cd deploy
cp .env.example .env
cp ../configs/config.example.yaml config.yaml
docker compose up -d --build
```

`.env` 中至少配置 `RB_BASE_URL`。容器默认以非 root 用户 `agent` 运行；绑定挂载工作区时，将 `AGENT_UID` / `AGENT_GID` 对齐宿主机目录属主。

完整版镜像默认提供容器内免密 sudo，方便 Agent 自行安装缺失软件包，这也意味着 Agent 在**容器内部**等价于 root。若需关闭：

```env
SUDO_NOPASSWD=false
```

入站网络应与 Tunnel 或反向代理共享。以 Docker 中的 Cloudflare Tunnel 为例：

```bash
docker network create cloudflared
docker network connect cloudflared <cloudflared-container>
```

隧道公网域名应指向 `http://runabout:8484`（不要从其他容器填 `127.0.0.1:8484`，那指向的是 Tunnel 容器自身）。

OAuth 状态和审计数据保存在 `mcp-data` Volume（`/var/lib/runabout`）中，切勿将该目录挂载进 Agent 工作区。

### 极简网关容器

纯远端机群模式（`fleet.expose_local: false`）下，可使用 `deploy/Dockerfile` 的 `gateway` 目标（基于 Alpine 3.24，约 30MB，只含 `runabout`、`openssh-client`、CA 证书与 `tini`，无 Bash / sudo / 开发套件）及 `deploy/docker-compose.gateway.yml`：

```bash
cd deploy
cp .env.example .env
cp ../configs/config.example.yaml config.yaml
docker compose -f docker-compose.gateway.yml up -d --build
```

也可以直接用 `make docker-gateway` 构建镜像。

## 裸机 / systemd

`deploy/runabout.service` 提供了 systemd Unit，[Releases](https://github.com/noir017/runabout/releases) 提供 Linux amd64 / arm64 预编译二进制与 `SHA256SUMS`。典型安装路径：

```text
/usr/local/bin/runabout
/etc/runabout/config.yaml
```

创建专用的 `agent` 用户后启用服务：

```bash
systemctl daemon-reload
systemctl enable --now runabout
```

需要额外权限时应通过 sudoers 精确授权，而不是以 root 运行服务。若处于纯远端网关模式（`fleet.expose_local: false`），可取消 `deploy/runabout.service` 中 `ProtectSystem=strict` 与 `ReadWritePaths=/var/lib/runabout /tmp` 的注释进一步收紧本机权限。

## 连接 MCP 客户端

MCP 端点：

```text
https://your.domain/mcp
```

已验证的客户端形态包括：

- **ChatGPT** Custom Connectors / 开发者模式
- **Claude Code**（远程 HTTP MCP）
- 其他支持远程 MCP + OAuth 的客户端

Claude Code 示例：

```bash
claude mcp add --transport http runabout https://your.domain/mcp
```

默认启用动态客户端注册（`auth.allow_dynamic_registration: true`），ChatGPT 依赖它自助接入；如需保护 `/oauth/register`，可配置 `auth.registration_token`。注册本身有上限：回调地址最多 10 个、每个不超过 2 KB，名字不超过 200 字；一直没人授权的客户端 24 小时后清掉，超过 100 个时先清最早的。

有些客户端在"验证这个 URL 是不是 MCP 服务器"的阶段会先裸发一次 `initialize`，拿到 401 就直接判定无效，不会去读 `WWW-Authenticate` 里指出的 OAuth 入口。实测 **Gemini 的自定义连接器**就是这样（`User-Agent: Google`，从 Google 服务端直连，既不带 `Origin` 也不带 `Authorization`）。这种客户端需要放行握手本身：

```yaml
auth:
  allow_unauthenticated_initialize: true
```

只有 `initialize` 与 `notifications/initialized` 能匿名通过，`tools/list`、`tools/call` 仍然要求 Bearer —— 鉴权中间件对每个请求都校验，匿名握手建立的会话在下一跳照样被挡。代价是 `serverInfo`（名字、版本）与 `instructions` 文本对匿名访问可见，工具清单不受影响。默认关闭。

另外，携带现存 `Mcp-Session-Id` 的 `DELETE /mcp` 关会话请求允许不带 Bearer 通过，避免部分客户端收尾时刷 401 日志（会话不存在时照旧返回 401）。

对于自动化或不使用 OAuth 的客户端，可生成静态 Bearer 令牌：

```bash
./bin/runabout gen-token
```

配置到 `auth.static_tokens`：

```yaml
auth:
  static_tokens:
    - name: "automation"
      token: "<token>"
      # allowed_targets: ["web1"]  # 可选：限制该令牌可访问的机器
```

客户端请求头携带：

```http
Authorization: Bearer <token>
```

## 健康检查与验证部署

手动检查：

```bash
curl -s https://your.domain/healthz | jq
curl -s https://your.domain/.well-known/oauth-protected-resource | jq
```

仓库自带端到端自检脚本：

```bash
./skills/runabout-deploy/smoke.sh https://your.domain [static-token]
```

脚本依次检查存活状态、OAuth 元数据、`401` 认证挑战、CORS 预检、MCP 握手与 `tools/list`。

## 配置

环境变量优先级高于 YAML 配置：

```text
RB_LISTEN
RB_BASE_URL
RB_DATA_DIR
RB_USER
RB_PASSWORD_HASH
RB_STATIC_TOKEN
RB_AUTH_DISABLED
RB_ALLOW_ANON_INITIALIZE
RB_LOG_LEVEL
RB_LOG_FORMAT
```

未通过 `-c` 指定配置文件时，可用 `RB_CONFIG` 指定路径。`RB_USER` 与 `auth.users` 里的用户同名时，`RB_PASSWORD_HASH` 覆盖它的密码；不同名则追加一个用户。

常用配置速查：

| 区域 | 配置 |
|---|---|
| 监听与会话 | `server.listen`、`server.base_url`、`server.trust_proxy`、`server.allowed_origins`、`server.session_ttl`、`server.strict_sessions`、`server.data_dir`、`server.read_timeout`、`server.write_timeout` |
| 身份认证 | `auth.users`、`auth.session_cookie_ttl` |
| 令牌有效期 | `auth.access_token_ttl`、`auth.access_token_sliding`（默认开：在用的令牌自动顺延，TTL 成了闲置上限）、`auth.refresh_token_ttl` |
| 客户端注册 | `auth.allow_dynamic_registration`、`auth.registration_token`、`auth.allow_unauthenticated_initialize` |
| 目标白名单 | `auth.static_tokens[].allowed_targets`、`auth.client_policies`（命中多条取交集，没有交集就一台都不许；`client_name: "*"` 用于没命中别的策略的客户端，不配的话它们不受限制） |
| MCP 工具 | `tools.disabled`、`tools.query.enabled` |
| Shell 执行 | `tools.shell.default_workdir`、timeout、`max_output_bytes`、`preview_bytes`、`max_spill_bytes`、`max_background`、`background_on_timeout`、`long_job_hint`、`env`、`env_strip_prefixes` |
| 文件与图片 | `tools.fs.max_read_bytes`、`tools.fs.max_output_bytes`、`tools.fs.max_image_*`、`tools.fs.image_max_edge`、`tools.fs.vision.*`、`tools.fs.image_url.*` |
| 搜索与匹配 | `tools.search.use_ripgrep`、`tools.search.max_results`、`tools.search.max_glob_results`、`tools.search.ignore_dirs` |
| 机群 | `fleet.expose_local`、`fleet.default_target`、`fleet.local_name`、`fleet.local_desc`、`fleet.hosts`（`ssh`、`workdir`、`approval`、`deny_paths`）、`fleet.ssh_command`、`fleet.probe_timeout`、`fleet.approval_check` |
| 文件访问策略 | `policy.write_deny_paths`、`policy.read_deny_paths`、`policy.deny_paths`、`policy.target_deny_paths`（写目录名就连里面的东西一起挡；通配写坏、机器名不存在会拒绝启动） |
| Shell 策略 | `policy.disabled_shell_rules`、`policy.downgrade_to_confirm`、`policy.extra_shell_rules` |
| 可选扩展 | `extensions.skill`、`extensions.fleetherd_task`（默认关闭） |
| 上游透传 | `upstreams`（默认关闭） |
| 项目 MCP 代理 | `project_mcp`（默认关闭） |
| 审计 | `audit.enabled`、`audit.log_args`、`audit.max_args`、`audit.file` |
| 源码地址 | `server.source_url` |

### Shell 策略示例

```yaml
policy:
  extra_shell_rules:
    - id: "no-terraform-destroy"
      action: "confirm"
      reason: "destroys cloud resources"
      hint: "run terraform plan -destroy first"
      command: "terraform"
      arg_regex: '\bdestroy\b'
```

`action` 可选 `deny`（永久拒绝）或 `confirm`（需二次确认）。修改策略规则后运行：

```bash
make test-policy
```

### 可选扩展工具（`skill` 与 `fleetherd_task`）

集成类工具统一放在 `extensions` 配置区块下，**默认全部关闭**，不改变核心工具集。启用后复用 `fleet` 执行通道、输出截断、超时、`allowed_targets` 校验与审计日志：

- `extensions.skill`：注册 `skill`（`list | search | read`），桥接目标机器上 `fleetherd skills` 的 BM25 检索与读取能力。
- `extensions.fleetherd_task`：注册 `fleetherd_task`（严格白名单 `agents | new | send | read | list | status | stop`），以 argv 安全传参调用 `fleetherd task-*`；带 `session_ref` 时仅在工具内部读取 `web-bridge` 映射并注入环境变量（明文 `FLEETHERD_TURN_TOKEN` 绝不落日志、绝不回显给模型）；可选配置 `web_ui_base_url` 在返回结果中附带 Web UI 直达链接；无 `session_ref` 时支持通过 `parent_topic` 或可配置的 `empty_topic_command` 挂载子任务。`stop` 必填 `topic`，转发为 `task-stop`。

## CLI

```text
runabout serve [-c config]                 启动服务器（默认子命令）
runabout hash-password [password]          生成 bcrypt 密码哈希
runabout gen-token                         生成随机静态 Token
runabout check-policy [-c config] 'cmd'    检查 Shell 策略如何处理命令
runabout clients [-c config]               列出 OAuth 客户端：备注、来源、最近调用、令牌到期
runabout clients revoke <id>               吊销一个客户端，id 写能唯一确定的开头几位即可
runabout version                           显示版本与许可信息
```

- `serve` 为默认子命令。未指定 `-c` 且未设置 `RB_CONFIG` 时，若 `/etc/runabout/config.yaml` 存在会自动加载，否则使用默认值加环境变量。
- `check-policy` 支持 `-c` 加载配置文件里的自定义规则；退出码：`0` 允许、`2` 拒绝、`3` 需要确认。
- `clients` 列表只读，服务运行时也能用。同一平台的多个账号客户端名往往一样，所以授权页有一个可选的「备注」框；浏览器已登录时，还没备注的客户端会先出一个确认页补上。授权页会写明凭证发往哪个主机；没授权过的来源即使浏览器已登录也要输密码。备注也会以 `client_label` 写进审计。「来源」是回调地址的指纹：回调地址里带账号编号的平台，来源相同就是同一个账号。
- `clients revoke` 删掉这个客户端的登记和全部令牌。运行中的服务约一秒内生效，命令会等它确认；服务没在运行就在下次启动时生效。要再用这个连接器，得在客户端那边删掉重新添加。
- 访问令牌、刷新令牌和浏览器登录态都绑定用户的 `password_hash`：改掉它（重新生成哈希也算）或删掉用户并重启，之前发给这个用户的授权全部失效；别的用户和普通重启不受影响。从没有这个机制的旧版本升级时，先用新版本启动一次再改密码——旧授权绑定的是新版本首次启动时的密码。

## Skills

`skills/` 目录包含用于部署与运维 runabout 的 Agent Skills（可软链接到 `.claude/skills/`）：

- `runabout-deploy` — 部署与自检
- `runabout-connect` — MCP 连接器配置
- `runabout-troubleshoot` — 排查连通性与 502 故障
- `runabout-harden` — 安全加固

详见 [skills/README.md](skills/README.md)。

## 开发与架构

```bash
make build
make build-amd64
make build-arm64
make fmt
make vet
make test
make check
make test-policy
make docker
make docker-gateway
make clean
```

主要内部包：

```text
cmd/runabout          CLI
internal/app          HTTP Server 组装
internal/auth         OAuth 2.1 和 Bearer 身份认证
internal/mcp          JSON-RPC、MCP 注册表与 Streamable HTTP
internal/tools        Shell 与 Agent 工具实现
internal/fleet        本机 / SSH 执行层与远端文件读写
internal/upstream     上游 MCP 透传与 project_mcp 动态连接池
internal/imaging      图片缩放转码与视觉描述
internal/media        内存临时图片链接仓库（/media/<token>）
internal/policy       Shell 规则、路径保护与确认令牌
internal/globmatch    支持 ** 的 glob 匹配
internal/audit        JSONL 审计日志
internal/config       YAML 配置与校验
internal/idgen        随机 ID 与密钥生成
```

- **添加工具**：实现 `mcp.Handler`（`Definition()` + `Call()`）并在 `tools.All()` 注册。保持默认工具集合精简，新增工具应提供现有工具无法清晰表达的新能力。
- **Shell 规则**：内置规则位于 `builtinCmdRules()`；能用 `command + arg_regex` 表达的规则优先写在 `policy.extra_shell_rules`，不必修改源码。
- **配置兼容性**：`configs/config.example.yaml` 会在测试中以严格模式（`KnownFields`）解析，修改配置结构时请同步更新示例配置。

## 兼容性

- MCP 协议：`2025-06-18`、`2025-03-26`、`2024-11-05`
- 传输层：Streamable HTTP
- MCP 端点：`POST /mcp`、`GET /mcp`（SSE）、`DELETE /mcp`（同时挂载 `/mcp/` 兼容尾斜杠）
- 长耗时 `POST /mcp`：执行超过 15 秒且客户端 `Accept` 包含 `text/event-stream` 时自动切为 SSE 流并定期发送心跳注释帧，避免反代或 CDN 首字节超时
- OAuth：OAuth 2.1 风格授权码 + PKCE、本地令牌签发与 RFC 7591 动态注册
- 架构：amd64 与 arm64

## 源码提供与许可证

runabout 采用 [GNU AGPL v3 or later](LICENSE) 许可证。Copyright (C) 2026 noir017。

如果你修改了 runabout 并通过网络对外提供服务，AGPL §13 可能要求向使用者提供对应的修改后源码。配置 `server.source_url` 指向你的代码仓库后，该链接会展示在服务根页面与 `/healthz`：

```yaml
server:
  source_url: "https://github.com/yourname/your-runabout"
```
