# TODO

标「需你定」的条目要先拍板再动手。

2026-12-19 增量核对：以 67272df 为界，之后有 3 个提交（e810879、3213d70、c0601ea），已发 v0.2.5，main 上没有未发版的提交，Release 流水线全绿。

## P1

- [x] 发 v0.2.4，带上 f813633 的 search 提速（需你定：发不发、什么时候发）
  - 已完成：v0.2.4（e44a42f，12-13）已发；之后又发了 v0.2.5（c0601ea，12-18，含 long_job_hint）
  - 为什么：最新 Release v0.2.3 不含 rg 读够即停和远端 grep 回退的修复；main 上 go test 已全绿
  - 出处：`git log v0.2.3..main`

- [ ] 加 push/PR 触发的 CI：go vet + go test -race，环境里装好 rg
  - 为什么：现在只有推 v* tag 才第一次跑测试，main 上的提交没有自动把关；v0.1.0 发版就因测试环境缺 rg 失败（0f8b6bf 才修）
  - 出处：.github/workflows/release.yml:13-15；docker.yml 只有 workflow_dispatch

- [ ] 修掉指向不存在工具的提示：read 遇到目录时不再说「请用 list_dir」，shell 的 label 描述不再提 shell_list
  - 为什么：list_dir 和 shell_list 没注册到 MCP，模型照提示调用只会失败
  - 出处：internal/tools/fs.go:111、internal/tools/shell.go:85、internal/tools/base.go:51

- [x] 远端 shell_kill 的返回里写明「只断开了 ssh，远端进程可能仍在运行」
  - 已完成：改为真的到远端终止并确认，确认不了才写可能仍在运行
  - 为什么：现在调用方会以为远端进程已经结束
  - 出处：DESIGN.md:377

- [ ] 远端文件工具合并 ssh 往返：一条 ssh 里先判断大小和类型，再决定要不要 cat，去掉单独的 ReadHead
  - 为什么：远端 read 每次串行 3 条 ssh（Stat、ReadHead、ReadFile），实测耗时约是同机单条 shell 的 2.5–2.7 倍，p50 3.9s（n=787）；edit/apply_patch 同理
  - 约束：大小判断必须在远端先做；否则非图片的大文件会按图片原始大小上限整段传回，才在本地被拒
  - 出处：internal/tools/fs.go:100-136，internal/fleet/fs.go:135/165/183

## P2

- [x] ssh 中途断开被误报成「连不上」：区分握手失败和中途断开；中途断开时保留已收到的输出，提示命令可能已部分执行
  - 已完成：靠开始标记区分，断开后连回去查命令还在不在；「只读工具重试一次」没做
  - 为什么：连接错误只靠 stderr 子串判断，`"Connection "` 会命中会话中途断开时的「Connection to X closed by remote host」，于是返回「连不上」并丢掉已收到的 stdout；频率低，但会误导调用方
  - 出处：internal/fleet/ssh.go:96-97/118，internal/tools/shell.go:286

- [ ] 审计日志按大小轮转
  - 为什么：audit.jsonl 只用 O_APPEND 打开，不轮转
  - 出处：internal/audit/audit.go 的 New
  - 同条里的「截断按 rune」已完成：共用 internal/mcp/util.go 的 Truncate

- [ ] 审计关联会话：先查客户端有没有在 `_meta` 或请求头里带会话标识，再定方案
  - 为什么：同一客户端同时开多个会话时，审计分不清是哪个；clientInfo/UA 只能区分客户端，MCP session 又太碎（一天半 503 个）
  - 出处：internal/audit/audit.go 的 Record 字段

- [ ] 同步文档
  - search 回退提示「glob、context_lines 等参数可能不生效」已过时（search.go:444、DESIGN.md:383）
  - ~~README 中英文的包列表补上 upstream、imaging、media、globmatch、idgen~~ 已完成（e810879）
  - DESIGN.md 补上 `tools.shell.long_job_hint`：3213d70 只改了 README 和 config 示例，DESIGN 的 shell 一节（`background_on_timeout` 那段）没提
  - skills/runabout-troubleshoot/SKILL.md:150 去掉 write、list_dir
  - deploy/.env.example:7、deploy/docker-compose*.yml、skills/runabout-deploy/SKILL.md:88/90 的版本默认值不再写 0.1.0
  - configs/config.example.yaml 补上 server.read_timeout、server.write_timeout、auth.issuer、tool_annotations.open_world
  - 为什么：文档与代码对不上，会误导部署和排障

- [ ] GHCR 镜像怎么维护（需你定：随 release 自动构建，还是在 README 里写明不维护）
  - 为什么：latest 停在 6aa8946，落后 main 31 个提交，直接 pull 的人拿到的是旧版（12-19：已落后 37 个提交、跨了 v0.2.4 和 v0.2.5 两次发版，docker.yml 最后一次运行仍是 11-22）
  - 出处：.github/workflows/docker.yml

## P3

- [ ] static_tokens 和 client_policies 支持 SIGHUP 热重载
  - 为什么：改令牌必须重启，会打断正在跑的后台任务
  - 出处：internal/auth/middleware.go 每个请求都读这两项

- [ ] 查停机时 srv.Shutdown 10 秒超时的原因
  - 为什么：停机日志多次出现 `context deadline exceeded`，后台子进程只发 SIGTERM、不等待退出
  - 出处：internal/app/app.go:240
