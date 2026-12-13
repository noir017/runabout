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

默认 MCP 工具面板限制为 **8 个工具**；配了 `fleet.hosts` 才会加上 `servers`。源码中仍可能保留一些旧实现，但它们默认不会暴露给 MCP 客户端。

| 工具 | 用途 |
|---|---|
| `shell` | 在配置的环境中执行 Bash 命令，支持前台和后台任务。 |
| `shell_output` | 读取后台任务捕获的 stdout/stderr。 |
| `shell_kill` | 向后台任务发送信号并终止任务。 |
| `servers` | 配了机群时：查看一台或全部机器的负载、内存、根分区、容器和失败的 systemd 单元。 |
| `read` | 读取文件，提供行号并限制输出大小。 |
| `edit` | 把文件里一段原文换成新文本（str_replace 式）；`old_string` 留空则新建文件。 |
| `apply_patch` | 使用精确的上下文补丁一次改多处或多个文件，而不是整体覆盖文件。 |
| `search` | 使用正则表达式搜索文件内容。 |
| `glob` | 根据 glob 模式查找文件，并限制结果数量。 |

这些工具有意覆盖 Agent 最核心的工作流：

```text
发现 → 检查 → 编辑 → 执行 → 观察
 │      │      │      │      │
 glob   read   edit   shell  output
 search        patch
```

`write`、`list_dir` 和 `shell_list` 在源码中仍可能保留，用于实现内部功能或其他场景，但默认不会出现在 MCP 工具列表中。这样可以减少模型的选择空间，并避免多个工具提供重复能力。

## 机群模式

默认只操作 runabout 所在的机器。配置 `fleet` 段后，同一个入口可以经 ssh 操作多台机器：

```yaml
fleet:
  ssh_command: ["ssh", "-o", "BatchMode=yes"]
  probe_timeout: 10s
  approval_check: ""        # 可选：退出码 0 表示这台机器当前已授权
  hosts:
    - name: web1
      desc: 对外服务宿主
      workdir: /srv/app        # 可选；不写就是远端登录用户的家目录
    - name: nas
      desc: 家庭 NAS
      approval: true
```

每台机器可以配 `workdir`，相对路径按它解析；不配就是远端登录用户的家目录。配了 `hosts` 之后会加上 `servers`，`shell`、`read`、`search`、`glob`、`edit`、`apply_patch` 都会多一个 `target` 参数，enum 列出全部机器名和本机；不配时没有 `target`，行为和单机版有两处有意差异：`shell` 的 `structuredContent` 不再重复放 stdout 和 stderr；`read`、`search`、`glob` 补全了只读 annotations。`servers` 会并行探测所有机器（结果缓存 30 秒），带 `target` 时返回单台详情。

本机在 `target` 里默认叫 `local`。runabout 直接装在某台机器上、而客户端原来是经 ssh 操作这台机器时，可以用 `local_name` 沿用原来的名字（`local_desc` 是它在 `servers` 里的说明），客户端写的 `target` 不用改；`local` 仍作为本机的别名被接受，配置里写 `local` 的地方（`default_target`、`allowed_targets`、`target_deny_paths`、扩展的 `target`）也一样。

标了 `approval: true` 的机器只有在 `approval_check` 退出 0 时才探测，否则跳过探测并显示"未探测"。runabout 不实现审批，审批由 ssh 层阻塞等待。

远端文件写回是原地覆盖（`cat > 文件`），inode 不变；多文件补丁写到一半断线无法回滚，结果里会列出已写入和未写入的文件。远端路径黑名单按字面匹配，不解析符号链接。

`read` 读图时会在长边超过 `image_max_edge`（默认 1568px）或体积超过 `max_image_bytes` 时自动缩小并转成 JPEG，返回文字里同时给出原尺寸和处理后尺寸。图片按文件头 magic 判定，不看扩展名；原始文件上限是 `max_image_source_bytes`（默认 32MB），不套用 `max_read_bytes`；`max_image_pixels` 和 `max_image_concurrency` 分别限制解码像素数和并发张数。

可选开启视觉描述（`tools.fs.vision`，默认关闭）：客户端看不到 MCP 图片块时，`read` 会再附一段文字说明。接口需兼容 OpenAI 的 `/chat/completions`，API key 只从 `api_key_env` 指定的环境变量读取。

可选开启按需临时图片链接（`tools.fs.image_url`，默认关闭）：开启后 `read` 多一个 `image_url` 参数（默认 `false`）。不传时照常返回 MCP 图片块，只在末尾多一句提示；传 `image_url=true` 时不再返回图片块，改为把处理后的图片放进内存，返回 `<server.base_url>/media/<token>` 下载链接（默认 5 分钟有效），给无法直接展示 MCP 图片的客户端下载到本地查看。`/media/` 不走 OAuth，靠 256-bit 随机 token 加短有效期保护，请求日志里 token 会被抹掉；`server.base_url` 必须是客户端能访问到的地址，例如 `https://mcp.example.com`。

可选开启只读查询工具 `query`（`tools.query.enabled`，默认关闭）：它只执行白名单内的只读命令（ls、cat、grep、journalctl、systemctl status、docker ps 等），不会触发确认；选项、子命令和 find 谓词都按允许列表校验，无法证明只读的命令会被拒绝并提示改用 `shell`。

## 上游 MCP 透传

可选的 `upstreams` 列表让一个 runabout 端点代管其他 MCP 服务，**默认关闭**（空列表）。每项把上游的一组工具以 `<prefix>_<工具名>` 暴露出去；runabout 不解释上游的业务语义。

```yaml
upstreams:
  - name: example                      # 唯一，用于日志与报错
    url: "http://127.0.0.1:8790/mcp"   # MCP Streamable HTTP 端点
    token_env: "EXAMPLE_MCP_TOKEN"    # Bearer 令牌的环境变量名；留空表示不带鉴权
    prefix: "ex"                       # 对外工具名为 ex_<工具名>
    tools: ["list_items", "read_item"]  # 必填白名单
    refresh_interval: 10m              # 默认 10m
    timeout: 60s                       # 默认 60s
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
- `instructions: true` 时，把上游 `initialize` 结果里的 `instructions` 追加到 runabout 自己的说明后面，段头写明上游名与工具名前缀（工具名为 `<prefix>_<原名>`）。还没连上的上游跳过；每段上限 8 KiB，超长截断并记一条 warn。
- 启动后在后台立即拉取工具列表，之后按 `refresh_interval` 定期刷新；描述、标题与 `inputSchema` 都来自上游。
- 只暴露白名单内的工具。对外工具集合由配置固定，上游宕机时 `tools/list` 仍然稳定。
- 工具定义有体积上限：`tools/list` 单页 4 MiB、所有分页累计 32 MiB；每个工具的 name、title、description 和 `inputSchema` 在解码时立即检查（128 B / 1 KiB / 64 KiB / 256 KiB）。白名单内的工具超限时只跳过本次刷新：沿用上一版定义（没有上一版则用占位定义），其余工具照常更新，每个坏工具只记一条 warn，不会让整次刷新失败。
- `tools/call` 原样转发，上游结果原样返回，包括 runabout 不认识的内容块与字段。
- 上游不可达只让对应工具返回错误，不影响 runabout 自身的工具。
- 透传调用和其他工具一样进审计日志，工具名为加了前缀后的名字。

## 项目 MCP 代理

`project_mcp`（`project_mcp.enabled`，默认关闭）让客户端按工作目录调用项目自己 `.mcp.json` 里声明的 MCP 服务，适合各项目各用一套服务和令牌、不想全部挂进 `upstreams` 的情况。对外只多这一个工具，靠 `action` 分发：`servers` 列服务、`list` 列工具（不带 `query` 时先附上该服务握手时给出的使用说明，上限 8 KB；可按 `query` 过滤）、`schema` 看单个工具的参数、`call` 调用。

```yaml
project_mcp:
  enabled: true
  allowed_roots: ["/srv/projects"]   # 只读这些目录树下的 .mcp.json；启用时必填
  allow_stdio: false                 # 是否允许启动 .mcp.json 里的 stdio 服务
  idle_ttl: 15m                      # 空闲连接回收时间
  timeout: 60s                       # 单次请求超时
```

- 从 `workdir` 往上找 `.mcp.json`，到 git 根目录或白名单根目录为止；符号链接解析后仍须落在白名单内。只读 runabout 所在机器上的文件，凭据不能使用本机（`expose_local: false` 或不在 target 白名单）时整个工具拒绝调用。
- 支持 Streamable HTTP（含 `headers`）和 stdio（`command`/`args`/`env`/`cwd`）。值里的 `${VAR}`、`${VAR:-默认值}` 从 runabout 进程环境展开，`tools.shell.env_strip_prefixes` 前缀的变量不展开。
- 连接按 `.mcp.json` 内容缓存，文件一改下次调用就重建，改令牌不用重启。
- stdio 服务启动前，命令行按 shell 的同一套规则检查：deny 级直接拒绝，confirm 级返回一次性 `confirm_token`，原样重发并带上令牌才启动。`env` 不参与检查，也不进审计。
- 令牌只在 runabout 内存里，`servers` 只显示服务名、传输方式和脱敏后的地址。

## 安全模型

runabout 的设计目标是运行在反向代理或 Tunnel 后面，而不是直接把自己的 HTTP 服务暴露到公网。

安全措施分为多个层次：

1. **边缘 HTTPS** — TLS 由 Cloudflare Tunnel、Nginx、Caddy 或其他入口层负责终止。
2. **OAuth 2.1 + PKCE** — 远程 MCP 客户端通过内置授权服务器进行认证。
3. **进程身份** — 命令使用运行 runabout 的 Unix 用户身份执行。
4. **Shell 策略** — 可以拒绝危险命令模式，或要求确认后执行。
5. **路径保护** — 文件操作可以限制敏感路径的读取和写入（远端路径按字面匹配）。
6. **确认令牌** — 需要审批的操作可以通过明确的确认令牌执行。
7. **审计日志** — 可以将工具调用记录为 JSONL 日志。

启用上游透传后还有两条边界：

- 所有透传工具共用 `token_env` 指定的一把上游令牌。runabout 不按调用方或工具拆分该令牌，上游工具也**不受** `auth.static_tokens[].allowed_targets` 与 `auth.client_policies` 约束。
- 上游的 `annotations` 默认原样透传，也可通过 `tool_annotations` 按工具覆写（如给未声明 annotations 的只读工具补 `read_only: true`）。runabout 不校验 `readOnlyHint`，也不对上游调用套用自己的 shell 与路径策略；真正的权限边界在上游。
- stdio 上游以 runabout 的 OS 权限运行子进程。runabout 只收窄它的环境变量（`PATH`、`HOME`、`LANG` 加 `env`），并不构成沙箱。

runabout 不依赖外部身份提供商。客户端注册（RFC 7591）、授权码 + PKCE、Token 签发和 Token 轮换均由本地服务处理。

**除非你明确希望赋予 Agent root 权限，否则不要以 root 身份运行 runabout。**

## 环境要求

- Go **1.25+**，如果需要从源码构建
- **Linux**
- 一个供 ChatGPT 等远程 MCP 客户端访问的公网 **HTTPS** URL

runabout 二进制程序默认监听普通 HTTP。TLS 和公网域名应由前置的反向代理或 Tunnel 负责。

## 构建

```bash
make build     # 构建 bin/runabout
make test      # 单元测试 + E2E 测试
make docker    # 构建 Docker 镜像
```

其他常用目标：

```bash
make fmt
make vet
make check
make test-policy
make clean
```

`make docker` 会构建基于 Debian-slim 的镜像，并包含常用的服务器管理和开发工具。支持 amd64 和 arm64。

## 部署

runabout 默认监听：

```text
127.0.0.1:8484
```

`server.base_url` 必须填写**公网 Origin**，并且必须与 MCP 客户端实际使用的 URL 完全一致。OAuth 元数据和重定向验证都依赖这个值。

### 1. 配置

```bash
cp configs/config.example.yaml configs/config.yaml
```

生成密码哈希：

```bash
./bin/runabout hash-password
```

将生成的 bcrypt 哈希写入：

```yaml
auth:
  users:
    - username: admin
      password_hash: "$2a$..."
```

设置公网 URL：

```yaml
server:
  base_url: "https://your.domain"
```

不要添加结尾的 `/`。

环境变量会覆盖 YAML 配置：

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

如果没有通过 `-c` 指定配置文件，可以使用 `RB_CONFIG` 选择配置文件。

### 2. Docker

```bash
cd deploy

cp .env.example .env
cp ../configs/config.example.yaml config.yaml

docker compose up -d --build
```

至少需要配置 `RB_BASE_URL`。

容器默认使用非 root 用户 `agent` 运行。`AGENT_UID` 和 `AGENT_GID` 通常应该与宿主机绑定挂载文件的所有者一致。

默认容器配置提供容器内部的免密码 sudo，方便 Agent 安装缺失的软件包。但这也意味着 Agent 可以在**容器内部**获得 root 权限。

如果希望使用更严格的配置：

```env
SUDO_NOPASSWD=false
```

Ingress 网络应该与 Tunnel 或反向代理共享。

对于 Cloudflare Tunnel：

```bash
docker network create cloudflared
docker network connect cloudflared <cloudflared-container>
```

将公网域名指向：

```text
http://runabout:8484
```

不要从其他容器中使用 `127.0.0.1:8484`，因为这里的 `127.0.0.1` 指向的是 Tunnel 容器自身。

OAuth 状态和审计数据存储在 `mcp-data` Volume 中：

```text
/var/lib/runabout
```

不要将该目录绑定挂载到 Agent 的工作区中。

### 3. 裸机 / systemd

仓库提供了 systemd Unit：

```text
deploy/runabout.service
```

安装二进制到（[Releases](https://github.com/noir017/runabout/releases) 有 linux amd64 / arm64 的预编译二进制和 `SHA256SUMS`）：

```text
/usr/local/bin/runabout
```

配置文件到：

```text
/etc/runabout/config.yaml
```

创建专用的 `agent` 用户，然后启动服务：

```bash
systemctl daemon-reload
systemctl enable --now runabout
```

需要额外权限时，应通过 sudoers 授权，而不是让服务本身以 root 身份运行。

### 4. 公网 HTTPS

ChatGPT 等远程 MCP 客户端要求使用 HTTPS。

#### Cloudflare Tunnel

可以通过 Tunnel 暴露 runabout，而无需开放服务器入站端口：

```bash
cloudflared tunnel --url http://127.0.0.1:8484
```

#### Nginx

示例配置：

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

关闭 buffering 对 Streamable HTTP / SSE 流量很重要，同时较长的 read timeout 可以让长时间运行的 Agent 任务正常完成。

## 使用

启动 runabout：

```bash
./bin/runabout serve -c configs/config.yaml
```

根路径：

```text
https://your.domain/
```

会提供一个简短的 Landing Page，其中包含 MCP Endpoint 和基本连接信息。

MCP Endpoint：

```text
https://your.domain/mcp
```

## 客户端

runabout 支持理解远程 MCP 和 OAuth 的客户端。

已验证的客户端包括：

- **ChatGPT Custom Connectors**
- **Claude Code**
- 其他支持 OAuth 的远程 MCP 客户端

Claude Code 示例：

```bash
claude mcp add --transport http
```

然后配置远程 MCP Endpoint：

```text
https://your.domain/mcp
```

默认启用动态客户端注册：

```yaml
auth:
  allow_dynamic_registration: true
```

ChatGPT 依赖动态注册。

如果希望保护注册 Endpoint，可以配置：

```yaml
auth:
  registration_token: "..."
```

有些客户端在"验证这个 URL 是不是 MCP 服务器"的阶段会先裸发一次 `initialize`，
拿到 401 就直接判定无效，不会去读 `WWW-Authenticate` 里指出的 OAuth 入口。
实测 **Gemini 的自定义连接器**就是这样：`User-Agent: Google`，从 Google 服务端直连，
既不带 `Origin` 也不带 `Authorization`。这种客户端需要放行握手本身：

```yaml
auth:
  allow_unauthenticated_initialize: true
```

只有 `initialize` 与 `notifications/initialized` 能匿名通过，`tools/list`、`tools/call`
仍然要求 Bearer —— 鉴权中间件对每个请求都校验，匿名握手建立的会话在下一跳照样被挡。
代价是 serverInfo（名字、版本）与 instructions 文本对匿名访问可见，工具清单不受影响。
默认关闭。

对于不使用 OAuth 的客户端，runabout 也支持静态 Bearer Token：

```bash
runabout gen-token
```

然后将生成的 Token 配置到：

```yaml
auth:
  static_tokens:
    - "..."
```

客户端发送：

```http
Authorization: Bearer <token>
```

## 验证部署

runabout 提供 Smoke Test：

```bash
./skills/runabout-deploy/smoke.sh https://your.domain [static-token]
```

该脚本会检查：

- 服务存活状态
- OAuth 元数据
- `401` 身份验证挑战
- CORS Preflight
- MCP Handshake
- `tools/list`

任一步骤失败都会返回非零退出码。

手动检查：

```bash
curl -s https://your.domain/healthz | jq
curl -s https://your.domain/.well-known/oauth-protected-resource | jq
```

## Skills

仓库包含用于部署和故障排查的 Agent Skills：

```text
skills/
├── runabout-deploy
├── runabout-connect
├── runabout-troubleshoot
└── runabout-harden
```

可以将它们链接到：

```text
.claude/skills/
```

详见 [skills/README.md](skills/README.md)。

## CLI

```text
runabout serve [-c config]        启动服务器
runabout hash-password [password] 生成 bcrypt 密码哈希
runabout gen-token                生成随机静态 Token
runabout check-policy 'command'   检查 Shell 策略如何处理命令
runabout version                  显示版本信息
```

`check-policy` 可以从配置文件中加载额外规则。

退出状态：

```text
0  允许
2  拒绝
3  需要确认
```

## 配置

大多数部署实际上只需要修改少量配置。

| 区域 | 配置 |
|---|---|
| 监听 / 公网 URL | `server.listen`、`server.base_url`、`RB_*` |
| 身份认证 | `auth.users`、`auth.session_cookie_ttl` |
| 客户端注册 | `auth.allow_dynamic_registration`、`auth.registration_token`、`auth.allow_unauthenticated_initialize` |
| 禁用工具 | `tools.disabled` |
| Shell | `tools.shell.default_workdir`、timeout、`max_background`、`background_on_timeout`、`env`、`env_strip_prefixes` |
| 机群 | `fleet.hosts`、`fleet.ssh_command`、`fleet.probe_timeout`、`fleet.approval_check` |
| 目标白名单 | `auth.static_tokens[].allowed_targets`、`auth.client_policies` |
| 文件访问 | `policy.write_deny_paths`、`policy.read_deny_paths`、`policy.deny_paths`、`policy.target_deny_paths` |
| Shell 策略 | `policy.disabled_shell_rules`、`policy.downgrade_to_confirm`、`policy.extra_shell_rules` |
| 可选扩展 | `extensions.skill`、`extensions.fleetherd_task`（默认关闭） |
| 上游透传 | `upstreams`（默认关闭） |
| 项目 MCP 代理 | `project_mcp`（默认关闭） |
| 审计 | `audit.enabled`、`audit.log_args`、`audit.file` |
| Source URL | `server.source_url` |

### Shell 策略示例

```yaml
policy:
  extra_shell_rules:
    - id: "no-terraform-destroy"
      action: "confirm"
      reason: "destroys cloud resources"
      hint: "run terraform plan -destroy first"
      command: "terraform"
      arg_regex: '\\bdestroy\\b'
```

规则可以设置为：

```text
deny
confirm
```

修改策略规则后运行：

```bash
make test-policy
```

### 可选扩展工具（`skill` 与 `fleetherd_task`）

集成类工具统一放在 `extensions` 配置区块下，**默认全部关闭**，不改变核心工具集。启用后复用 `fleet` 执行通道、输出截断、超时、`allowed_targets` 校验与审计日志：

- `extensions.skill`：注册 `skill`（`list | search | read`），桥接目标机器上 `fleetherd skills` 的 BM25 检索与读取能力。
- `extensions.fleetherd_task`：注册 `fleetherd_task`（严格白名单 `agents | new | send | read | list | status | stop`），以 argv 安全传参调用 `fleetherd task-*`；带 `session_ref` 时仅在工具内部读取 `web-bridge` 映射并注入环境变量（明文 `FLEETHERD_TURN_TOKEN` 绝不落日志、绝不回显给模型），无 `session_ref` 时支持通过 `parent_topic` 或可配置的 `empty_topic_command` 挂载子任务。`stop` 必填 `topic`，转发为 `task-stop`。

## 架构

仓库由几个职责明确的组件组成：

```text
cmd/runabout
    CLI

internal/app
    HTTP Server 组装

internal/auth
    OAuth 2.1 和 Bearer 身份认证

internal/mcp
    JSON-RPC 和 Streamable HTTP

internal/tools
    MCP Tool 实现

internal/fleet
    本机 / ssh 执行层与远端文件读写

internal/policy
    Shell 规则、路径保护和确认令牌

internal/audit
    JSONL 审计日志

internal/config
    YAML 配置和校验
```

### 添加工具

实现：

```text
mcp.Handler
```

其中包含：

```text
Definition()
Call()
```

然后通过：

```text
tools.All()
```

进行注册。

默认工具集合应该保持精简。新增工具应该提供现有工具无法清晰表达的新能力，而不是简单地为已有操作提供另一种实现方式。

### Shell 规则

内置 Shell 规则位于：

```text
builtinCmdRules()
```

每条规则都应该提供明确的原因，以及 Agent 可以据此采取行动的提示。

如果一个规则可以通过：

```text
command + arg_regex
```

表达，优先使用配置中的 `extra_shell_rules`，而不是直接修改源码。

### 配置兼容性

`configs/config.example.yaml` 会在测试中以严格模式解析。修改配置结构时，请确保示例配置与配置 Struct 保持同步。

## 源码提供

runabout 使用 AGPLv3 许可证。

如果你修改 runabout，并通过网络向用户提供修改后的服务，AGPL §13 可能要求这些用户能够获得对应的修改后源码。

设置：

```yaml
server:
  source_url: "https://github.com/yourname/your-runabout"
```

让用户能够访问与当前运行版本对应的源码仓库。

## 兼容性

- MCP 协议：`2025-06-18`
- 同时支持：`2025-03-26`、`2024-11-05`
- Transport：Streamable HTTP
- MCP Endpoint：`POST /mcp`
- SSE：`GET /mcp`
- Session 终止：`DELETE /mcp`

协议和 OAuth 实现均维护在项目源码中。

## 许可证

[GNU AGPL v3 or later](LICENSE)

Copyright (C) 2026 noir017.
