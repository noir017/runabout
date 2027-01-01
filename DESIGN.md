# 设计说明

这份文档记录 runabout 的结构、每处取舍的理由，以及威胁模型。
代码里的注释解释"这段在做什么"，这里解释"为什么这么做"。

## 1. 目标与约束

**目标**：让 ChatGPT 网页版能像个人助理一样操作一台 Linux 服务器——查状态、改配置、跑部署、看日志。

由此推出几条硬约束：

| 约束 | 来源 | 影响 |
|---|---|---|
| 必须是 remote MCP + Streamable HTTP | ChatGPT 不能连 stdio | 传输层只做 HTTP，不做 stdio |
| 必须支持 OAuth 2.1 + 动态客户端注册 | ChatGPT 自定义连接器的接入方式 | 自带一个完整授权服务器 |
| 不能依赖交互式确认 | ChatGPT 不支持 MCP elicitation | 危险操作用"令牌二次确认"代替弹窗 |
| 单次调用有超时 | HTTP 请求的现实 | shell 必须支持后台执行 + 轮询取输出 |
| 工具描述就是给模型的说明书 | 模型只看得到 description 和 schema | 描述里写清用法、边界和拦截规则 |

## 2. 分层

```
cmd/runabout        CLI：serve / hash-password / gen-token / check-policy / clients
  └── internal/app         装配：把各层拼成一个 http.Handler（Build 可被测试直接调用）
        ├── internal/auth      OAuth 2.1 授权服务器 + Bearer 校验中间件
        ├── internal/mcp       JSON-RPC 消息层、工具注册表、Streamable HTTP 传输
        ├── internal/tools     8 个默认 MCP 工具 + 配 fleet 时的 servers（另有 3 个保留实现但默认不暴露）
        ├── internal/fleet     机群执行层：本机 / ssh Runner，远端文件读写
        ├── internal/upstream  接入其它 MCP 服务：upstreams 白名单透传与 project_mcp 按目录发现
        ├── internal/imaging   读图前的缩放、重编码与可选视觉描述
        ├── internal/media     内存临时媒体仓库与 /media/<token> 下载端点（可选）
        ├── internal/policy    shell AST 解析、风险规则、路径黑名单、确认令牌
        ├── internal/audit     JSONL 审计日志
        ├── internal/config    配置结构、默认值、校验
        ├── internal/globmatch 支持 ** 的通配匹配
        └── internal/idgen     随机 id / 密钥 / 哈希
```

`app.Build(cfg, log) (*Built, error)` 与 `app.Run(path)` 分开，是为了让集成测试能用 `httptest`
跑完整的 OAuth + MCP 链路，而不必猜端口、也不必把装配逻辑在测试里重写一遍。
`internal/app/e2e_test.go` 就是这么覆盖"动态注册 → 授权 → 登录 → 换令牌 → initialize → 调工具"的。

## 3. 为什么手写协议层和 OAuth

社区有 MCP 的 Go SDK，也有现成 OAuth 库。这里都没用，理由：

- **协议层**：MCP 的服务端职责本身很薄——JSON-RPC 分发 + 会话管理 + 几个方法，加起来不到 500 行。
  而 OAuth 挑战头、`resource_metadata` 发现、Origin 校验这些要跟传输层紧密配合，套在 SDK 外面反而绕。
- **OAuth**：需要的是一个"极小但完整"的授权服务器——单用户、无 scope 细分、令牌存文件。
  通用库带来的模型（client 存储抽象、多 grant 插件、JWT 签名密钥轮转）在这里全是负担。

代价是要自己盯规范。已实现的点：授权码一次性、PKCE 强制 S256、refresh 轮换（旧的连带失效）、
令牌只存 SHA-256 摘要、redirect_uri 精确匹配、`WWW-Authenticate` 带 `resource_metadata`。

## 4. 危险命令拦截：为什么用 AST 而不是正则

正则黑名单挡不住变形。`rm\s+-rf\s+/` 这条规则可以被绕过的方式包括：

```bash
rm --recursive --force /      # 长选项
rm -fr /                      # 换顺序
rm  -rf   /                   # 多空格
sudo rm -rf /                 # 前缀包装
rm -rf "$HOME"                # 变量
bash -c 'rm -rf /'            # 引号嵌套
RM=rm; $RM -rf /              # 动态命令名
```

改成解析 shell 语法树后，判定基于"这条命令实际的 argv 是什么"：

1. **解析**（`shellparse.go`）：用 `mvdan.cc/sh/v3/syntax` 解析成 AST，遍历所有 `Stmt`，
   把每条简单命令还原成 `Argv []string` + `Unresolved []bool`。
   - 词还原时展开单双引号，`$HOME` 和 `~` 会被真实展开（直接影响"是不是在删家目录"的判定）；
     其他变量与命令替换标记为 unresolved。花括号先展开、反斜杠先还原，和 bash 真正执行的 argv 一致；
     展开结果太多（`{1..100000}`）或写法看不准的，整个词按 unresolved 算。
   - 剥掉 `sudo`/`doas`/`nohup`/`env`/`timeout`/`nice`/`xargs`/`flock`/`busybox` 这类不改变语义的前缀命令。
     它们各自哪些选项带值，统一写在 `wrappers.go` 的 `wrapperSpecs` 表里，剥的时候连值一起跳过
     （`sudo -u root rm` 里的 `root` 不是命令）；遇到表里没有的选项就说不准命令从哪开始，要求确认
     （`wrapper-unknown-option` 规则）。加一个前缀命令只要在表里加一行。
   - 递归解析 `bash -c "…"`、`eval "…"`、`su -c "…"`、`env -S "…"`、`watch "…"`、`ssh host "…"`、别名的内容，
     以及 `bash <<EOF`、`sudo -i <<EOF` 里的内层脚本，一层引号不能当护身符。最多往里看 6 层，再深的要求确认。
     里面夹着外层不知道取值的变量时，那一处写成变量引用，其余照样检查；连命令名都来自这种变量（`bash -c "$CMD"`）的才要求确认。`docker exec`、
     `docker run`（含 podman、compose）和 `chroot` 里的命令也照样检查，但那里的路径不是宿主机的，
     deny 一律降成 confirm。
   - 管道单独建视图，供"下载后直接喂给解释器"这类跨命令规则使用。
2. **风险分级**（`risk.go`）：`classifyPath` 把路径映射到 allow/confirm/deny。
   阶梯是：根目录、家目录、`/etc` `/usr` `/boot` 等关键目录 → deny；关键目录的子目录、
   任意一级绝对路径、`/home/别人`、裸 `*`、`.` → confirm；项目内的具体路径 → allow。
   路径先 `filepath.Clean`，所以 `$HOME/..` 会被识别成 `/home`。
3. **规则**（`shellrules.go`）：25 条内置规则，分单命令 / 管道 / 原文三类。原文规则用来兜住
   AST 不好表达的模式（fork bomb），以及**语法解析失败时的降级**——出错位置之前的语句照样逐条过规则
   （bash 边读边执行，它们会真的跑），之后的部分解析不了，又含破坏性关键词就要人确认，不闭眼执行。
4. **裁决**（`guard.go`）：取所有 finding 里最严格的动作，配置可按 id 关闭规则或把 deny 降级为 confirm。

### 为什么大部分是 confirm 而不是 deny

拦得太狠，助理就没用了：运维本来就要重启服务、清日志、改防火墙。所以只有"没有任何正当用途"的
才 deny（`rm -rf /`、抹盘、fork bomb），其余给一次确认机会。

确认令牌（`confirm.go`）绑定 `sha256(工具名 + 机器 + 命令原文 + 工作目录 + stdin + env)`：
一次性、限时 5 分钟、任何一样改一个字符就失效。这样模型没法"拿着上次的令牌去执行另一条命令"——
e2e 测试里专门验了这一条。只绑命令不够：`rm -rf "$DIR"/` 换个 env 删的就是另一个目录，
所以确认提示里也会列出命令引用到的 env 值。规则也看得到这些取值（`env` 里写 `F=~/.ssh/id_rsa`、命令写
`cat "$F"`）：不看取值和代入取值各判一遍，取更严的，取值只用来多发现问题，不用来放行原本说不准的命令。

`stdin` 会被当脚本执行时（`bash`、`sh -s`、`ssh host bash`），内容和命令一样过规则；
带了脚本文件或 `-c` 时它只是数据，不检查。

给模型的行为要求只有一条，写在 `ConfirmRule` 里，服务说明、`shell` 和 `project_mcp` 的工具说明、被拦时的返回都引用它：
**对话里有人时，先说明命令会做什么、有什么后果，用户同意后再带令牌重发；没人可问时（例如在做别人派的子任务）
不带令牌重发，换成范围更小的命令，或者不做并在回复里说明**。这是提示层面的约束，不是强制的，但配合审计日志够用。

### 已知边界

- `eval "$CMD"`、`$(curl …)` 这类内容运行时才确定的命令，静态分析看不到。做法是把这类
  "证明不了安全"的情况归到 confirm（`eval-dynamic` 规则），而不是假装安全。
- 凭据判定看不到运行时才有的路径：`cat "$f"`、`cat 清单 | xargs cat`、`find ~ -name id_rsa -exec cat {} +`、
  远端的软链接，以及 `tar c ~`、`grep -r x ~` 这种从更上层目录扫下来的。
- 只剥 `wrapperSpecs` 表里的前缀命令：`nsenter`、`systemd-run`、`kubectl exec` 之类后面跟的命令看不到。
- `docker run -v /etc:/data … rm -rf /data` 按容器里的路径判定，不会换算成挂进去的宿主机目录。
- 喂给 shell 的脚本、喂给 xargs 的参数只认写在命令里的：`-c`、`<<EOF`、`<<<`、`cat <<EOF |`、`echo … |`、
  `printf … |`。`bash < 文件`、`ls | xargs rm -rf` 看不到要执行、要删的是什么，照常放行。`find … | xargs …` 按 `find -exec` 判。
- 拿到 shell 的人可以写个脚本文件再执行，脚本内容不过规则。这不是漏洞而是设计：
  shell 按需求就是完整权限，拦截层的目标是**挡住误操作和顺手的灾难**，
  不是防御一个存心搞破坏的对手。真要防后者，需要的是容器隔离和只读挂载，不是命令过滤。

## 5. 文件工具

- **路径黑名单只作用于文件工具**，不作用于 shell。原因：shell 明确要完整权限，
  而文件工具是模型最常"顺手"调用的东西，凭据文件（私钥、云 token）一旦被 `read` 出来就进了对话历史，
  等于泄露给模型服务方。所以 `**/.ssh/id_*`、`**/.aws/credentials`、`**/.config/gh/hosts.yml`
  这些默认禁读；shell 里读它们则是 confirm 级——因为 `git push`（用密钥但不打印）必须放行。
- **shell 读凭据的判定**（`credentials.go`，`read-credentials` 规则）：名单是反过来的，只有知道不输出内容的
  命令（`ls`、`stat`、`chmod`、`ssh`、`git` 等）不管，其余命令的参数碰到凭据路径就确认。
  - 相对路径按工作目录和脚本里 `cd` 过的目录都比一遍；本机执行时再解一次软链接，和 `read` 一致。
  - 通配（`cat ~/.ssh/*`）不展开，只看写法有没有可能碰到；递归读（`grep -r`、`tar c`、`cp -r`、`rsync -a` 等）
    的目录参数若是专门放凭据的目录（`~/.ssh`、`~/.aws`）也确认。`/etc` 和家目录不算，否则
    `grep -r xxx /etc` 也要确认。
  - 只是拿去用的不管：`scp -i`、`--private-key`、`--kubeconfig`；公钥 `*.pub` 不管。
  - `deny_paths` 走同一套判定：读、写、删都直接拒绝；只是可能碰到、或命令不认识的，要求确认。
- **软链接逃逸**：本机 `Resolve` 会对路径中已存在的部分做 `EvalSymlinks`，保留不存在的尾部，
  所以 `/tmp/x -> /etc/shadow` 挡得住。匹配时同时用解析后路径和原始输入比一遍。
  远端路径先按写法比一遍；看文件状态时远端会带回解开软链、展开 `~` 之后的真实位置（文件还不存在时是它会落在哪），
  再按它比一遍，不多花来回。`search` 的起点也先换成真实路径。
- **服务自己的 data_dir 自动进黑名单**，否则 agent 可以直接改 `oauth.json` 给自己签令牌。
- **授权绑定口令摘要**：令牌、刷新令牌、登录态记下签发时 `password_hash` 的摘要，使用时核对。旧记录在启动时
  一次补齐，不等首次使用——否则改密码前没用过的旧令牌会在改完之后被补成有效的。对不上的只是不认、不删，
  配置改回来还能接着用。
- **刷新令牌轮换留 60 秒宽限**：响应在路上丢了、客户端并发刷新，都会拿同一个 refresh 再来一次，期内照样换新；
  过了宽限期又出现，说明有别人拿着它，整次授权的令牌全部吊销，审计记 `refresh_replayed`。用过的记录单独放一张表，
  退回旧版本时会被忽略，不会当成还能用的。
- **吊销走投递箱**：`clients revoke` 只在 `data_dir/revoke.d/` 放一个以客户端 id 命名的文件，由服务进程删登记、
  删令牌、写审计。命令不能直接改 `oauth.json`，运行中的服务会拿内存状态整体回写。
- **写文件要么整份写成，要么原文件一个字节不变**，本机（`localwrite.go`）和远端（`remotewrite.go` 的
  `putScript`）同一套规矩：同目录写好临时文件 → 核对字节数和原内容 → 改名换上去。断线、磁盘满都只坏在临时文件上。
  新建用硬链接占名字（不支持时用独占创建），已有同名文件绝不盖掉。
  - 远端早先是 `cat > 文件` 原地覆盖，为的是保住 inode；但它先清空再收数据，断线就剩半个文件，
    所以改成换 inode。代价是下面几种文件换了会出别的问题，一律拒绝并说明原因，不悄悄退回原地写：
    被单独挂进容器的文件（容器认 inode，会一直看到旧内容；查各进程的 mountinfo）、有硬链接的、
    保不住权限、属主或 ACL 的、所在目录不可写的。确实要改就用 shell 原地写，风险由调用方明确承担。
  - 改名只看目录的权限，所以动手前另外查一次文件本身能不能写：只读文件不会被悄悄换掉。
  - 说不准有没有写成时（写的途中断线）照实说"要么原样，要么整份写成"，不说成单纯的连不上。
- **同一个文件的改动排队**（`filelock.go`）：模型常一口气发出几个 `edit` 改同一文件，HTTP 层是并发执行的。
  `edit` 和 `apply_patch` 按"机器 + 解开软链后的路径"加锁，从读内容到写回都在锁里；多文件补丁按路径排序后依次加锁。
  排队最多等 `tools.shell.default_timeout`：机器卡住时排在前面的要到点才放开锁，后面的不能一个接一个地等下去。
  锁只管得住 runabout 自己，所以写之前再核对一次内容（远端比对摘要），和读到的不一样就报冲突、不写。

### read 一次读多段

网页客户端每轮的工具调用次数有上限，而 `read` 占了全部调用的三分之一，多数只读一小段。所以 `read` 多一个
`files` 数组，每项有自己的 `path`、`offset`、`limit`；原来的单个用法不变。

- **schema 不写 oneOf**：网页客户端对它支持差。`path` 因此不再标必填，两个都给或都不给时由工具报错说明。
  有的客户端会把用不到的参数填成空值，空的 `path`、空数组都当没给。
- **检查只有一份**：单个和批量共用 `resolvePath`（按写法查黑名单）与 `statProblem`（按真实位置再查），被拦的每一段各记一条审计。
- **远端固定两条 ssh**：一条看全部文件的状态，在本机查完真实位置后，再一条把能读的取回来；被拦的文件不会去读。
  各段输出靠随机标记行切开，内容是任意字节也不会混（`internal/fleet/batch.go`）。有文件找不到时再多一条去找候选文件名，一批只找一次。
- **只取要的那几行**：不像单个读取那样把整个文件读进来数总行数，标题里只写“后面还有”或“到文件末尾”，超过 `max_read_bytes` 的文件也能直接读。
- **总量**：全部段合计不超过 `tools.fs.max_output_bytes`，按顺序给，放不下的列在开头，写成能直接照抄的 `files` 参数。
  第一段至少给一行，照着续读总能往前走。一次最多 20 段。
- **图片、二进制**：图片提示改用 `path` 单独读，免得一次塞回几十 MB；二进制和单个读取一样拒绝。

### 读图：缩放与重新编码

截图是模型最常见的输入之一，但一张 4K PNG 轻松超过几 MB，原来 `read` 超过 4MB 就直接报错。
现在图片走单独的原始大小上限（`fs.max_image_source_bytes`，默认 32MB），读进来后交给 `internal/imaging`：

- 长边超过 `fs.image_max_edge`（默认 1568）或体积超过 `fs.max_image_bytes` 时，等比缩小并编码为 JPEG（质量 80）；
  仍然超限就先降质量，到 40 后再按超出比例缩尺寸。1568 是模型读图前的常见长边，再大只是白费带宽。
- 缩放用 `disintegration/imaging` 的 Lanczos：临时缓冲是 `目标宽×源高×4` 字节，25MP 图峰值约 145MB；
  `golang.org/x/image/draw` 的 kernel 缩放器要 `×32` 字节（float64），同样输入峰值 350MB 以上。
- 没超限的图原样返回，不重新编码，避免无谓的画质损失。
- 解码前先用 `image.DecodeConfig` 检查像素数（`fs.max_image_pixels`，默认 30MP），挡住"小文件解出巨图"的解压炸弹。
- 是不是图片看文件头 magic，不看扩展名：改名成 `.png` 的大文本仍按 `max_read_bytes` 拒绝，不会整个读进内存。
- 同时处理的图片张数由 `fs.max_image_concurrency` 控制（默认 2），避免多个大图一起解码打爆内存。
- 支持 png/jpeg/gif/webp/bmp；动图 GIF 只取第一帧。透明区域铺白底，因为 JPEG 没有 alpha。
- 返回文字同时给出原尺寸和处理后尺寸，模型能知道图片被缩过。

已知边界：重编码会丢掉 ICC 色彩配置，广色域照片的颜色可能略有偏差。EXIF 里的方向会先转正再缩放。

### 视觉描述（可选）

有些客户端不把 MCP 的 image 内容块交给模型，图片对模型等于不可见。`tools.fs.vision` 可以配一个
OpenAI 兼容的 `/chat/completions` 接口：启用后 `read` 除了 image 块，再附一段文字描述。
提示词要求模型逐字转写图中文字、描述界面状态、原样引用报错。

- `base_url` 与 `model` 都非空才启用，默认关闭。
- API key 只从 `api_key_env` 指定的环境变量读取，配置文件里不出现密钥。
- 描述用压缩后的图片，省 token；调用失败只在结果里附一句原因，图片照常返回。
- 错误文本不回显上游响应体；BaseURL 里的 userinfo、query 和 API key 会先抹掉再返回。
- 这是同步调用，超时由 `vision.timeout` 控制（默认 30s），不要设得比客户端工具超时还长。

### 按需临时图片链接（可选）

视觉描述是文字兜底，丢细节。另一条路是让 agent 自己把图下载到本地，用客户端本地的看图能力看。
`tools.fs.image_url.enabled` 打开后，`read` 多一个可选布尔参数 `image_url`：

- **默认行为不变**：不传或传 `false` 时照常返回原生 image 块，不生成链接。既不影响能直接展示 MCP 图片的客户端，
  也保留原生入口，方便以后验证客户端是否已支持 MCP 图片。只在结果末尾多一句提示，告诉看不到图的 agent 可以带 `image_url=true` 重读。
- 传 `true` 时，压缩后的图片写进 `internal/media` 内存仓库，返回 `<server.base_url>/media/<token>`：
  不再返回 image 块，只有文本说明（完整链接、有效期、下载后用本地看图工具打开、看完删临时文件）和
  `structuredContent` 里的 `url`、`url_expires_at`。视觉描述照常附加。
- 未启用时 schema 里没有 `image_url`；调用方硬传 `image_url=true` 会得到明确的未启用错误。对非图片文件 `image_url` 被忽略并注明。
- 工具说明与提示只说"客户端无法直接展示 MCP 图片块时"，不写死任何客户端名。

下载端点的安全取舍：

- `/media/` 不挂 OAuth，因为拿链接去下载的一方（agent 侧的 curl 等）没有 Bearer。保护完全靠 token：
  `crypto/rand` 生成的 32 字节（256-bit）随机数，RawURL base64 编码；有效期默认 5 分钟（`ttl`），可选 `one_time` 下载一次即失效（HEAD 不消费）。
- token 就是凭据，所以请求日志与 panic 日志里的 `/media/<token>` 一律写成 `/media/[redacted]`；
  工具返回正文本来就不进日志和审计。
- 只允许 GET/HEAD，其余 405；缺失和过期都返回 404，不区分。响应带 `Cache-Control: no-store`、
  `X-Content-Type-Options: nosniff` 和 sandbox CSP，内容只当图片用。
- 内存有界：`max_items`（默认 32）和 `max_total_bytes`（默认 64MB）超限时淘汰最旧的；过期条目在读取时惰性删除，
  另有后台协程定期清扫，进程关停时随 `Built.Close` 停止。重启即全部失效，这是有意的。
- 启用时 `server.base_url` 不能为空，链接以它为前缀；它必须是客户端能访问的地址（通常是反代后的 https）。

### apply_patch 为什么用 V4A 格式

选了 codex 那套 `*** Begin Patch` / `@@` 信封，而不是标准 unified diff，理由：

1. **不带行号**。模型不需要先数行，改动也不会因为行号偏移而失败。
2. **ChatGPT 对这个格式最熟**——它本来就是给这类模型设计的。

定位策略是三级放宽：精确匹配 → 忽略行尾空白 → 忽略首尾空白，用了后两级会在结果里提示。
模型经常吃掉行尾空白，为这点让整个补丁失败不值得，但也要让人知道发生了什么。

放宽的只是"怎么找到这一处"，不是"可以顺便改空白"：上下文行一律写回文件里的原文，新增行按这一块
"补丁里的缩进 → 文件里的缩进"换算，换行符沿用旁边那行（CRLF 文件不会变成一半一半）。
上下文能对上好几处、又没有可用的 `@@` 提示时报错并列出行号，和 `edit` 一致；前面的块已经定了位置的，
只往下找。成功后回显每块改在第几行，改错地方时一眼能看出来。

**多文件要么全成功要么全不动**：先把所有文件都算完（`compute`），一个都不写；全部通过后才逐个落盘
（`commit`）。补丁改到一半失败是最难收拾的状态。

算的时候按文件记"补丁算到目前为止的样子"（`patchFile`），同一个文件写了几段就接着算，最后只写一次；
先 Delete 再 Add 同一路径、改名后接着改也因此成立。改名的目标已经有文件时报错，除非补丁前面先删了它。
路径是软链时，改内容落在它指向的文件上，删除和改名只动链接本身；本机黑名单对两者都查。

失败信息刻意写得可操作：上下文找不到时打印期望匹配的前 5 行，并明确让模型"先 read 确认再重试"。
对已存在的文件用 `Add File` 会提示改用 `Update File`，或先 `Delete File` 再新建。这些都有测试守着。

### 参数名写错要报错

`decodeArgs` 遇到不认识的参数名就报错并列出可用的，不执行。早先是静默忽略：传了 `cwd`、`timeout`
（正确的是 `workdir`、`timeout_ms`），命令照样在默认目录跑，谁也看不出来。`cwd` 太常见，有 `workdir`
的工具把它当同义词收下。

### 为什么另加 str_replace 式的 edit

V4A 是 OpenAI 模型的母语，别家模型不熟：Claude Code、Gemini CLI 都用"原文 → 新文本"替换。
实际客户端以 Gemini、Amazon Quick 这类非 OpenAI 模型为主，apply_patch 约一成调用失败，
大多是"@@ 块的上下文在文件里找不到"，每次失败都要多一轮重读重写。所以单处改动交给 `edit`，
apply_patch 保留给多处、多文件、重命名、删除这些需要一起成败的改动。

- 先按原文精确找；找不到再按整行套用和 apply_patch 相同的放宽规则（`lineMatchers`），并在结果里提示。
  old_string 首行不带缩进时，新文本首行沿用文件那行的缩进——精确匹配时缩进本来就留着，放宽时也不该吃掉。
- 匹配到多处而没设 `replace_all` 直接报错并列出行号，不猜改哪一处。
- 文件里有 CRLF 时 `\n` 和 `\r\n` 两种写法都匹配，写入跟着改动处那一行的换行符，混着用的文件也不会改乱。
- 成功后回显改动附近的新内容（带行号，过长只留头尾），模型不用再 read 一次就能核对缩进。
- `old_string` 留空表示新建文件（两家 CLI 都是这个约定），文件已存在时拒绝。

## 6. 只读 query 工具

`query` 是一个可选工具（`tools.query.enabled`，默认关闭）。它存在的理由不是安全，而是**客户端的确认弹窗**：
有的客户端对没有 readOnlyHint 的工具一律当写操作处理，查个日志也要用户点一次。`query` 标了
readOnlyHint / idempotentHint、destructiveHint=false，让模型有一个不弹确认的查询入口。

它不执行任意命令。`internal/policy/readonly.go` 按 AST 节点类型做允许列表，只放行简单命令、
管道（|、|&）、&&、||、;。赋值语句、声明语句（export/declare/readonly/local/typeset）、函数定义、
子 shell、块、算术、test 子句、if/for/while/case、后台 &、只有重定向没有命令的语句、`$'...'`
一律拒绝。

完整命令清单：ls、cat、head、tail、grep、rg、find、df、du、free、ps、uptime、ss、ip、journalctl、
systemctl、docker、stat、file、wc、sort、uname、hostname、id、whoami、pwd、which、echo、printf、
printenv、nproc、date、lsof、netstat、lsblk、blkid、lscpu、who、last、md5sum、sha256sum、base64、
cut、tr、dig、realpath、readlink、dirname、basename、logread。

- 选项走允许列表：长选项按完整名字精确匹配（`--out=` 不会被当成 `--output`），短选项按字母判定；
  带值的选项会跳过下一个 token，所以 `journalctl --since '-1 hour'`、`date -d '-1 day'` 可用。
  find 的谓词单独按允许列表判定。哪些选项带值只在 `cmdSpec` 里写一份，校验选项、找
  systemctl / docker 的动词、检查选项值里的凭据路径都从它走，否则 `systemctl --message show stop x`
  会把 `show` 当成动词。
- 判定用的是还原后的 argv：`find . \-delete`、`sort {-o,out} in` 里的转义和花括号先按 bash 的规则还原，
  再查选项；`find . \( … \)`、`'*.{a,b}'` 照常可用。
- 命令名前缀只允许不带选项的 sudo（`sudo ls`）；env、timeout、nice、command、xargs、nohup 等包装
  一律拒绝。命令名带 `/`、带变量赋值前缀（`PATH=... ls`、`LD_PRELOAD=... ls`）、带 `~user/...`
  这类 ExpandHome 不处理的写法，也一律拒绝。
- 子命令级判定：`systemctl` 只允许 status、is-active、is-enabled、is-failed、is-system-running、
  get-default、show-environment、list-units、list-unit-files、list-timers、list-sockets、list-jobs、
  list-machines、show、cat、help；`docker` 顶层只允许 ps、images、logs、inspect、stats、version、
  info、top、port、diff、events、history、search，container/image/network/volume/system/node/service/
  context/compose 下只允许对应的 ls/ps/inspect/logs/history/df/info/events/show/config/top/images/version；
  `ip` 的全局选项单独走允许列表（-b/-batch/--batch/-force 拒绝），对象后只允许 show/list/ls/get 或
  不带动词；`find` 拒绝 -exec/-delete；`journalctl` 的 --vacuum/--rotate 等写选项不在白名单；
  `sort` 拒绝 -o；`rg` 拒绝 --pre。
- 写重定向（>、>>、&>）、无法静态确定的读重定向（`cat < $FILE`）、命令替换、进程替换、含变量且
  无法展开的参数、解析不出来的命令名，一律拒绝；读重定向的目标也要过凭据路径检查。
- uniq 已移出白名单，因为它的第二个位置参数就是输出文件。
- 判定失败时返回具体原因，并提示改用 shell。

在只读白名单之外，还会再跑一遍现有的 shell 风险规则：shell 里需要二次确认的命令（例如读取私钥）
不能借 query 绕过确认。执行直接复用 shell 的本机逻辑（超时、进程组、输出截断），只是不签发确认令牌。

## 7. shell 的后台执行

HTTP 调用有超时，但编译、备份、压测动辄几分钟。所以 `shell` 支持 `run_in_background=true`，
返回进程 id，再用 `shell_output`（支持 `only_new` 增量读、`wait_ms` 先等再读）和 `shell_kill` 收尾。
`only_new` 时 `wait_ms` 不必等满：有了新输出、约 1 秒内不再增加（输出不停时最多再攒 5 秒）就返回，
agent 用很长的 `wait_ms` 轮询也能及时看到进展。
`wait_ms` 的上限就是 `max_timeout`，和前台命令一样：它们都占着一次调用不放，能挂多久由同一件事决定（要压在客户端断开之前）。
等待中客户端断开、取消，只结束这次等待：后台进程不受影响，`only_new` 的游标也不动。凡是可能耗时的事
（等待、连回远端查命令还在不在）都排在取输出之前，取之前再看一眼调用有没有被叫停。取走之后、响应送达之前
那一瞬间断开仍会漏，服务端分不清对方收到没有；这时不带 `only_new` 读一次就能拿回全部。
后台任务按机器归属：凭据配了 `allowed_targets` 时，只能查、读、杀白名单内机器上的任务，
别的任务的 id 与不存在的 id 得到同样的回答；同一白名单内的不同会话可以接着读。

两个细节：

- **后台进程用独立的 `context.Background()`**，不绑在发起它的那次 HTTP 请求上，
  否则请求一结束进程就被杀。
- **所有子进程放进独立进程组**（`Setpgid`；远端命令见第 14 节），超时和 `shell_kill` 都对**整个进程组**发信号。
  只杀父进程会留下一堆孤儿——`npm`、`make`、`docker compose` 全都会 fork。
  超时的处理是先 `SIGTERM`、留 3 秒清理时间，组里还有进程（包括主进程退了、自己不理 TERM 的子进程）
  再对整组 `SIGKILL`。正常结束时不杀，用 `&` 留在后台的程序不受影响。
- **`命令 &` 不算启动失败**：输出管道由 runabout 自己读，不交给标准库（它在主进程结束后会掐断管道）。
  前台命令的主进程一结束，最多再等 3 秒就按它的退出码返回，并注明还有后台子进程；管道继续读、内容丢弃，
  所以留下的程序再输出也不会被 SIGPIPE 杀掉（runabout 自己退出时除外）。后台任务里则一直算运行中，
  输出接着收，`shell_kill` 连同留下的子进程一起结束。
- **前台超时默认转后台而不是杀掉**（`tools.shell.background_on_timeout`）。网页端常不传
  `timeout_ms`，长命令被默认 2 分钟杀掉后只能从头再跑。前台命令的进程同样用独立 context
  启动，超时时 `fleet.Spec.Detach` 把仍在运行的进程交给 `ProcManager` 登记，返回进程 id 和
  已有输出（另维护一份 stdout+stderr 按时间合并的输出，转后台后 `shell_output` 接着读）；
  后台进程已满才照旧杀。`timeout_ms` 传到 `max_timeout` 时也照样转。转过去的进程和
  `run_in_background` 一样没有总时长上限：`max_timeout` 管的是一次调用最多挂多久（要压在客户端
  断开之前），不是进程寿命。`query` 不转后台。
- **调用方断开、取消，服务停机，都不是超时**。请求的 context 被取消时不转后台，照旧杀掉进程组，
  审计记 `client_gone`、`canceled` 或 `shutdown` 而不记退出码，免得和命令自己的非零退出混在一起。
  和超时一样如实说停没停：确认停掉了才写“已被终止”，远端还没开始的写“没有执行”，确认不了的写“可能还在运行”
  并给出远端进程号（见第 14 节）。没有自己说明的工具由 `mcp.Server` 统一写“可能已经生效，也可能还在执行”。

输出用 `capWriter` 截断：**保留开头一半和结尾一半，省略中间**。命令输出通常"开头有报错、
结尾有结论"，只留 head 或只留 tail 都会丢关键信息。
（这里踩过一个坑：`Write` 必须返回输入的完整长度，否则 `io.Writer` 约定下会被判为 short write，
`exec` 会直接报"启动命令失败"。e2e 测试抓到了这个 bug。）

超限时完整输出落盘，头尾合计仍给到 `max_output_bytes`。v0.2.9 到 v0.3.2 只给 8000 字节，想的是完整内容反正在文件里、
不必占上下文；实际上刚超一点的输出反而少一半，审计里超限的调用有三分之一以上随后又去打开落盘文件，
白多一次往返。想要小预览仍可设 `preview_bytes`。
后台任务的 `only_new` 从中途的游标读起，开头一半早已交付过，所以它的收集器末尾留足整个上限（`keepFullTail`），
否则新增再多也只拿得出半个上限。

## 8. 传输层细节

- `POST /mcp` 提交消息、`GET /mcp` 开 SSE 下行流、`DELETE /mcp` 结束会话，符合 Streamable HTTP。
- **关会话的 `DELETE` 可以不带令牌**，前提是带着一个现存会话的 `Mcp-Session-Id`：有些客户端
  （如 Gemini）关会话时不带 `Authorization`，401 掉只会刷日志、会话白等到 TTL 才回收。
  这种请求只能删掉指名的那个会话，不读请求体、不执行任何方法，最坏结果是该客户端要重新 initialize。
  没有会话 id、会话不存在、或别的方法，照旧要令牌。
- **会话默认宽松**：规范要求客户端回传 `Mcp-Session-Id`，但实际客户端不一定照做。
  找不到会话时默认隐式补一个（`strict_sessions: false`），确定客户端规范的话可以打开严格模式。
- **Origin 校验**只在请求带 `Origin` 时生效（防 DNS rebinding）；非浏览器客户端不带该头，不受影响。
- 全是通知的请求返回 `202` 且无响应体；协议版本按客户端请求协商，不认识的版本回落到最新支持版。
- **取消通知**（`notifications/cancelled`）按“会话 + 请求 id”找到在跑的工具调用并叫停，不再回它的结果；
  有些 SDK 在用户按停止、或自己等超时时只发这条通知，并不断开原来的连接。没带会话头的客户端按
  “凭据 + 请求 id”找，对应多个时分不清是谁的，都不动。`initialize` 不能取消。
- 工具内的 panic 被 `safeCall` 兜住并转成 isError，单个坏工具不会带崩服务。

**一次工具调用恰好一条 `tool_call` 审计**，不管它怎么结束。`mcp.Server` 登记正在执行的调用（`calls.go`），
分三种情况：

- **正常结束、客户端断开**：工具返回后写。
- **停机**（SIGTERM / SIGINT）：先叫停全部调用、收掉 GET 下行流，再关 HTTP 服务，客户端来得及收到
  “服务正在停机或重启”；期间来的新调用不执行。10 秒还没结束的由停机流程代写，写明可能还在执行。
- **崩溃、断电、被强杀**：调用开始时在 `<审计文件>.inflight/` 里登记一个文件，结束记录写完才删。
  下次启动把剩下的补成 `interrupted: true` 的记录，靠 `call_id` 认出已经写过的，不会重复。登记不做 fsync，
  和审计文件本身一样，断电可能丢最后几秒。

记录里的 `target` 是工具实际落到的机器（`AuditScoper`，省略参数时是默认机器），`upstream` 是上游名，都不从参数里猜。
不存在的工具也记一条。后台任务结束时另有一条 `process_end`：`call_id` 指回起它的那次调用，
退出码、停机、崩溃的标法和 `tool_call` 一样。

审计写失败不挡命令执行，但不会悄悄断掉：`/healthz` 的 `audit` 变成 `failing`，恢复后补一条 `audit_gap` 写明丢了几条，
半截记录会截掉。每次写之前核对路径上还是不是打开着的那个文件，被轮转走或删掉就新建。

**错误分层**：参数结构不对（模型不该犯的错）→ JSON-RPC error；工具执行失败、策略拦截 →
`isError: true` 的正常结果。后者模型能看到内容并自我修正，前者是协议级问题。

## 9. 威胁模型

| 威胁 | 应对 |
|---|---|
| 陌生人访问端点 | OAuth 2.1，401 带 `resource_metadata` 引导授权；默认只监听回环 |
| 诱导用户授权假客户端 | 注册开放、名字随便填，所以授权页写明回调主机；没授权过的来源（回调地址指纹）提示首次连接，浏览器已登录也要输密码 |
| 授权码被截获 | 强制 PKCE S256，授权码一次性且 5 分钟过期 |
| 令牌泄露 | 落盘只存 SHA-256 摘要；refresh 轮换，旧的连带失效，用过的再次出现就吊销整次授权；可 `/oauth/revoke` 吊销。滑动续期（默认开）让在用的访问令牌一直有效，泄露的令牌只要被持续使用也不会自然过期，得靠吊销：`runabout clients revoke` 吊销单个客户端，改 `password_hash` 或删用户收回该用户的全部授权 |
| 模型误删数据 | shell AST 规则 + 确认令牌 + 文件路径黑名单 |
| 模型泄露凭据 | 凭据文件禁读（文件工具）/ 需确认（shell）；`/proc/*/environ` 同样处理，`env_strip_prefixes` 剔掉的变量不能从那里读回 |
| agent 自己改策略/令牌 | data_dir、配置文件及其备份、同目录的 `.env*` 自动进读写黑名单（文件工具拒绝，shell 读取要确认）；配置文件别的用户可读时启动打 WARN |
| agent 把服务自己弄死 | 识别针对自身进程/单元的 kill、systemctl stop 并要求确认 |
| 事后无法追责 | 每次调用、判定、登录都落 JSONL 审计；停机、崩溃时没跑完的调用也有一条（见第 8 节） |
| DNS rebinding | Origin 白名单 |
| 密码爆破 | bcrypt cost 12；用户名不存在时也走一次同等强度的比对，避免时序探测；按用户名加来源递增等待，只按用户名会让任何人都能把真用户锁在外面 |
| 借 `.mcp.json` 起任意进程或读出机密 | stdio 服务默认不开，开了也先过 shell 规则；`env_strip_prefixes` 的变量不展开 |

**不在防御范围内**：拿到有效令牌的人等于拿到了这台机器上该运行身份的全部权限。
这是功能定义，不是缺陷。想缩小爆炸半径应该在部署层做——用低权限用户跑、容器化、
敏感目录不挂进去、需要提权的操作用 sudoers 精确授予。

## 10. 测试策略

- `internal/policy/guard_test.go`：**40+ 条"必须放行"的日常命令**（`rm -rf ./node_modules`、
  `git reset --hard`、`docker compose up`、`chmod -R 755 ./public`、`dd of=/tmp/swapfile`……）
  和成组的"必须拦下"用例，外加专门的绕过尝试（`nohup sudo`、`sh -c` 嵌套、复合语句、`$HOME` 展开）。
  `everyday_test.go` 另有上百条日常命令的判定对照，改规则前后必须一致。
  这两类用例同等重要：**误拦一条常用命令，助理就变得难用**。
- `internal/policy/readonly_test.go`：成组的 query 放行/拒绝用例，覆盖白名单、写重定向、命令替换、
  子命令级拦截（systemctl/docker/ip/find/journalctl）和"不能借 query 读私钥"。
- `internal/imaging/*_test.go`：长边缩放、体积超限时的质量/尺寸收敛、像素上限、GIF 首帧、BMP/WebP 解码，
  以及视觉接口的成功、HTTP 失败、空描述和超时。
- `internal/media/store_test.go`：token 熵与拷贝语义、TTL 过期与后台清扫、按条数/字节淘汰最旧、
  one_time（HEAD 不消费）、下载端点的 405/404 与安全响应头。
- `internal/tools/edit_test.go`：edit 的唯一/多处/replace_all、找不到时回显最接近内容与行号前缀提示、
  空白放宽且不丢首行缩进、CRLF、留空新建、黑名单。
- `internal/tools/file_write_test.go`：改文件的底线。并发改同一文件、读写之间被外部改过、传到一半断线、写满、
  目录或文件没有写权限、硬链接、软链、CRLF 与没有结尾换行、缺命令的精简系统，本机和远端各跑一遍。
- `internal/tools/readbatch_test.go`、`internal/fleet/batch_test.go`：批量读取夹着黑名单路径、指向它的软链、不存在的文件，
  总量超限后照着提示续读不重不漏，远端连接次数，各种远端 shell 下与逐个读取结果一致。
- `internal/tools/shell_wait_test.go`：等待上限跟随 `max_timeout`；等待中被 RST 断开（转 SSE 前后）、取消，进程和输出都还在。
- `internal/tools/tools_test.go`：apply_patch 的更新/新增/删除/重命名/dry-run/空白容错/
  **失败时不落盘**、read 的行号与二进制拒绝、write 的原子与追加、search/glob 的忽略规则、
  shell 的超时/stdin/后台任务全链路；`image_test.go` 覆盖读图默认原生返回、`image_url=true` 链接模式、
  未启用时报错与切换提示文案。
- `internal/app/e2e_test.go`：起真实 HTTP 服务，跑完整的动态注册 → 授权 → 登录 → 换令牌 →
  initialize → tools/list → 调工具；并验证 401 挑战头、授权码不可重放、
  确认令牌不可挪用/不可复用、被拦命令确实没执行；开启 `image_url` 时还跑通"读图拿链接 → 不带令牌下载 →
  日志里只有 `/media/[redacted]`"。
- `internal/config/config_test.go`：**校验 `configs/config.example.yaml` 能被严格模式解析**，
  防止示例配置和结构体脱节——这种问题通常要等部署时才暴露。

## 11. 可扩展点

- **加工具**：实现 `mcp.Handler`（`Definition()` + `Call()`），在 `tools.All()` 里挂上。
  配置 `tools.disabled` 可以按名字下线。
- **加规则**：配置里 `extra_shell_rules` 支持 `command` + `arg_regex`；
  更复杂的判定在 `builtinCmdRules()` 里加一条，写清 `reason` 和 `hint`
  （hint 是给模型看的整改建议，别省）。
- **换认证**：`auth.Server.Protect` 是标准中间件，要接外部 OIDC 就替换它，其余不动。
- **多用户**：`auth.users` 已经是列表，令牌里带 subject，审计也记了。
  真要做多用户还需要按 subject 分权。目前能分的只有机器：静态令牌和 OAuth 客户端
  （`auth.client_policies`，按 client_id 或 client_name 匹配，`client_name: "*"` 兜底）可以各配 `allowed_targets`；工具和规则对所有人相同。

## 12. 许可与 AGPL 第 13 条

项目按 AGPL-3.0-or-later 授权。选它而不是 MIT，是因为这类"代人操作服务器"的工具很容易被
包装成闭源 SaaS 卖出去；AGPL 的网络条款要求改动后对外提供服务时必须开放对应源码。

代码里为此留了一处配套设计：`server.source_url`（默认指向上游仓库）会渲染在服务根页面上，
同时出现在 `/healthz` 里。第 13 条要求"向通过网络使用该程序的用户提供获取源码的机会"，
一个网络服务最自然的落点就是它自己的首页。**部署改过的版本时请把这个配置指向你自己的仓库**，
否则源码链接指向的是上游代码，而不是使用者实际在跑的那份。

自己部署给自己用不触发这条义务——第 13 条约束的是"让其他人通过网络使用"。

## 13. 有意没做的事

- **细粒度 scope**：单人使用场景下，多一层 scope 只会让接入更容易出错。拿到令牌即拥有全部工具。
- **内置 TLS / Let's Encrypt**：这台机器上已经有反代或隧道，再塞一套证书管理是重复劳动。
- **数据库**：单实例、令牌数量以十计，JSON 文件 + 原子替换足够，省一个依赖就省一处运维。
- **工具级 sandbox**：真正的隔离应该由容器提供，在应用层做半套沙箱只会给人虚假的安全感。

## 14. 机群（可选）

配了 `fleet.hosts` 之后，同一个 MCP 入口可以操作多台机器；不配时工具里不出现 `target`，行为和单机完全一样。本机保留名是 `local`。

- **执行层**（`internal/fleet`）：本机沿用独立进程组、超时和头尾截断；远端执行 `ssh_command + 主机 + 一条命令`，由远端登录 shell 解析，workdir 拼成 `cd -- '<dir>' || exit 1` 加换行（进不去就一句都不执行，退出码非零；写成 `&&` 只管得住命令里第一个分号之前的那段），env 用 `export` 拼进去。`tools.shell.env` 传给本地 ssh 进程，审批脚本从那里读等待时长。
- **远端命令的开始与终止**（`remoteproc.go`）：杀掉本地 ssh 只是断开连接，远端命令照跑，所以：
  - 命令前面加一段开始标记，把登录 shell 的进程号、进程组、启动时刻写到标准错误，runabout 收下后去掉这一行。
  - 有副作用的命令写完标记还要等 runabout 回一声才执行。没回过就一定没执行，"没连上，没有执行"才说得准；
    代价是多一个来回，只读命令和写之前会核对内容的脚本（`Spec.Repeatable`）省掉。
  - 超时、调用方断开、`shell_kill` 都另开一条 ssh 去终止：先 TERM，3 秒后还在就 KILL，再确认还在不在。
    OpenSSH 下登录 shell 是进程组长，对整组发信号；dropbear（OpenWrt）下命令和整条连接同组，改为顺着父子关系找。
    进程号加启动时刻一起核对，号被别人用了不会误杀。
  - ssh 以 255 结束时连回去看一眼：还在跑就说还在跑，不再当成"连不上"。
  - 要审批的机器只有 `approval_check` 通过才会另开 ssh，不会为此再弹一次审批。
  - 还没开始就超时的前台命令不转后台，直接取消。
- **`target` 参数**：enum 直接写进工具 schema，参数描述每台机器一行，模型不用先调发现工具。
- **workdir**：每台机器可以配 `fleet.hosts[].workdir`，作为 shell 和文件工具相对路径的基准；不配就是远端登录用户的家目录，shell 不会 cd 到本机的 `default_workdir`。
- **`servers`**：总览并行探测，单台超时 `fleet.probe_timeout`，结果缓存 30 秒。`approval: true` 的机器只有 `approval_check` 退出 0 才探测，否则跳过探测并显示"未探测"；没配 `approval_check` 就不探测。runabout 不实现审批，审批仍然是容器里那条会阻塞的 ssh。
- **文件工具**：通过 `FS`（Stat / ReadFile / Replace / Create / Move / Remove）操作目标机器，远端实现经 Runner 执行 `cat` 和几段 POSIX sh 脚本；看状态只用 `[` 和 `ls`，因为 OpenWrt 的 busybox 默认不带 `stat`。只有明确不存在才算不存在，没权限看、连不上都照实报错，不会把已有文件当成新文件。图片字节拿回来后走同一个 `imageResult`，本机和远端没有分叉。每一步以 `tools.shell.default_timeout` 为限，机器卡住时到点报错并放开文件锁。
- **确认令牌**：指纹里含 `target`（见第 4 节），本机签发的令牌不能拿到别的机器上用；审计记录带 `target`。

### 已知边界

- **没有 `readlink` 的远端查不出软链指向哪**：这种机器上 `read` 只能按写法比黑名单，`edit` / `apply_patch` 直接拒绝改软链。
  shell 规则在远端不解软链：`cat /tmp/x`（`/tmp/x -> /etc/shadow`）看不出来。
- **停不掉就说停不掉**：连不回去、或远端进程换了用户（如 `sudo` 起的）时终止不了，结果里写"可能还在运行"和远端进程号，不说已终止。命令自己 `setsid` 出去的守护进程和本机一样不受影响。
- **多文件写回不能回滚**：`apply_patch` 先把所有文件取回、在本地算完，全部通过后才逐个写；远端写到一半断线时无法回滚，结果里会列出已写入和未写入的文件；其中每个文件都是完整的旧内容或新内容。
- **单文件挂载的检测是尽力而为**：靠读各进程的 mountinfo，`/proc` 开了 `hidepid`、或没有 awk 时查不出来，这时改名会成功，但容器要重启才看得到新内容。
- **探测脚本只保证 POSIX sh**：`servers` 的探测只用 `uname`/`cut`/`awk`/`df`/`command -v`，busybox 上能跑；远端 search/glob 有 rg 用 rg，没有就退回 `grep -rnE` 和 `find`，回退时部分参数可能不生效。
- **文件名含换行时 glob 会跳过该文件**：结果按行传回，换行文件名没法表示，查状态时查不到就跳过；这是已知限制。
- **远端 glob 先排序再截断**：列表命令的结果在远端按 `sort_by` 排好，只送回前面一批（rg 是上限加 200 个，find 是上限加 2 万个，因为带目录的 glob 要回来再筛）。筛完不够数而那批是满的，会注明结果不完整。没有 `stat` 的机器用 `ls` 和 `date` 代替。

## 15. 接入其它 MCP 服务

有两条路把别的 MCP 服务的工具转给客户端，代码都在 `internal/upstream`，共用同一套 HTTP / stdio 客户端。

| | `upstreams` | `project_mcp` |
|---|---|---|
| 配在哪 | runabout 的配置文件 | 项目目录里的 `.mcp.json` |
| 谁看得到 | 所有客户端，工具以 `<prefix>_<工具名>` 直接出现在 tools/list | 只多一个 `project_mcp` 工具，传对 `workdir` 才找得到服务 |
| 改了怎么生效 | 重启 runabout | 下次调用时，配置变了的那个服务自动重建连接 |
| 适合 | 每个会话都要用的服务 | 只该在某个项目里出现、各项目各带一套服务和令牌 |

### upstreams：白名单透传

- **白名单必填**：只暴露 `tools` 里列出的工具。上游新加的工具不会自己冒出来，客户端看到什么只由配置决定。
- **定义在后台拉**：启动时每个上游拉一次，之后按 `refresh_interval` 刷新；还没拉到时给占位定义，参数原样转发，上游晚起不拖累 runabout 启动。
  刚启动时的第一批 `initialize` 和 `tools/list` 会等首次拉取结束，最多 3 秒，整个进程只等这一次：客户端可能缓存结果，一开始拿到占位就会一直是占位。
  单个工具定义超过大小上限时沿用上一版，不让整次刷新失败。
- **令牌只走环境变量**：HTTP 上游用 `token_env` 写变量名，配置里没有明文。stdio 子进程只继承 PATH、HOME、LANG，再加配置里的字面值，runabout 自己的机密不会带过去。
- **重发只认显式幂等**：只有 `tool_annotations` 里标了 `idempotent: true` 的工具，遇到连接重置、EOF、SSE 读超时才重发一次。
  `read_only` 不算：它常被用来免掉客户端的确认弹窗，标了的工具未必真没有副作用，重发可能把一次写做两遍。
- **上游重启后自己恢复**：旧会话被回 404，或回 400 且响应体提到会话、未初始化时，重新握手并重发一次（请求没有被执行，重发安全）；
  其他 400 只换会话，不重发。
- **没拿到结果时说清楚能不能重试**：报错分两种。没连上、还在握手就失败的，写“请求没有发出，可以重试”；
  请求已经到了上游手里（超时、客户端离开、断线、5xx、读不出结果），写“可能已经执行，也可能还在执行，重试前先查结果”。
  上游用 JSON-RPC error 或 4xx 明确答复的照原样转。超时和离开时另外给上游补发 `notifications/cancelled`：断开连接按规范不等于取消。
- **返回有大小上限**（`capUpstream`，project_mcp 同样适用）：`max_output_bytes` 以内逐字节原样转；超过的和 `shell` 一样落盘，
  只给头尾预览和路径，否则一次查询就能塞满模型的上下文。正文以外的字段（`structuredContent` 等）截一半就不是合法 JSON 了，
  小的留着，放不下的整个去掉、另存一份并说明。图片和音频不算在内也不动：截头尾没有意义，截了客户端就显示不出来。
- **stdio 进程是大家共用的**：启动和写入都不跟着某个调用方走，谁中途离开只是自己不再等。只有上游一直不读输入、
  单次写入超过 `timeout` 才判定失联并杀掉。
- **stdio 上游卡死会自己重启**：定时的 `tools/list` 连续 2 次超时、期间一条消息都没收到，就杀掉整组进程按退避重启；
  不拿 `tools/call` 超时判断，慢工具会被误杀。主进程退出后最多再等 3 秒输出管道，被它拉起的子进程占着也算退出。
- **说明默认不转**：`instructions: true` 时才把上游握手给的说明接在 runabout 自己的说明后面，每个上游最多 40 KiB。说明会进每个会话的上下文，所以要显式打开。

### project_mcp：按目录发现

upstreams 对所有会话生效，但有些服务只该在某个项目里用，挂成全局既占每个会话的工具列表，也把它暴露给无关的会话。
project_mcp 让项目自带 `.mcp.json`，客户端按工作目录去发现和调用。

- **只有一个工具**：靠 `action` 分出 `servers` / `list` / `schema` / `call`。`.mcp.json` 里有多少服务，tools/list 都不变长；代价是模型要多走一步，先 `list` 再 `call`。
- **目录白名单**：`workdir` 必须是绝对路径，解析符号链接后要落在 `allowed_roots` 里；从它往上找 `.mcp.json`，碰到 `.git` 或出了白名单就停。不传 `workdir` 时用 shell 的 `default_workdir`。
- **`${VAR}` 在服务端展开**：url、headers、command、args、env、cwd 支持 `${VAR}` / `${VAR:-默认值}`，从 runabout 进程的环境取值，仓库里的 `.mcp.json` 因此可以不写地址和令牌。
  `tools.shell.env_strip_prefixes` 里的前缀不展开：这些变量本来就不给子 shell，不能借 `.mcp.json` 绕出来。
- **stdio 先过 shell 规则**：`allow_stdio` 默认关。打开后，启动命令按 shell 的同一套规则判定，deny 直接拒，confirm 走确认令牌。
  不这样的话，往白名单目录里写一份 `.mcp.json` 就能让 runabout 起任意进程，绕开 shell 的拦截。已缓存的连接不再检查，这个服务的配置改了、重建时会重新检查。
- **连接缓存**：按 `.mcp.json` 路径加服务名缓存，这个服务展开后的配置变了就重建，空闲超过 `idle_ttl` 回收。
  换新或回收时还有调用在用旧连接的，等它们跑完再关。
- **说明跟着 `list` 给**：`list` 不带 `query` 时先输出服务握手时给的说明（同样 40 KiB 上限），再列工具；带 `query` 时不附，免得每次过滤都重复几 KB。
  说明要握手后才有，所以不放在只读 `.mcp.json`、不连服务的 `servers` 里。
- **只在本机**：`.mcp.json` 读的是 runabout 所在机器，stdio 服务也在本机起，等于在本机执行；凭据不能用本机（`expose_local: false`，或 `allowed_targets` 里没有本机）时一律拒绝。

### 已知边界

- **按目录开通不是权限隔离**：能用本机的客户端，只要把那个目录当 `workdir` 传进来就能调。它解决的是“不该出现的会话里别出现”，要隔离得靠 `allowed_roots` 和凭据的 `allowed_targets`。
