// runabout 把一台 Linux 机器的基础操作能力（shell、文件读写、检索）
// 通过 MCP over Streamable HTTP 暴露出去，自带 OAuth 2.1 授权服务器，
// 可直接作为 ChatGPT 的自定义连接器使用。
//
// Copyright (C) 2026 noir017
// 本程序依 GNU Affero General Public License v3 或更新版本授权，详见 LICENSE。
// 因为它是网络服务，AGPL 第 13 条要求：修改后对外提供服务时，必须让使用者
// 能拿到对应源码——服务根页面的源码链接由 server.source_url 控制。
//
// SPDX-License-Identifier: AGPL-3.0-or-later
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/term"

	"github.com/noir017/runabout/internal/app"
	"github.com/noir017/runabout/internal/audit"
	"github.com/noir017/runabout/internal/auth"
	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/idgen"
	"github.com/noir017/runabout/internal/policy"
)

const usage = `runabout —— 给 agent 用的服务器基础工具 MCP 服务

用法：
  runabout serve [-c 配置文件]      启动服务（默认子命令）
  runabout hash-password [密码]     生成 bcrypt 密码哈希，填到 auth.users
  runabout gen-token                生成一个随机静态令牌，填到 auth.static_tokens
  runabout check-policy '命令'      查看某条 shell 命令会被策略如何处理
  runabout clients [-c 配置文件]    列出已授权的客户端：备注、来源、最近调用、令牌到期
  runabout clients revoke <id>      吊销一个客户端，id 写开头几位即可
  runabout version                  打印版本与许可信息

不写 -c 时依次找 RB_CONFIG 指的文件、/etc/runabout/config.yaml。

环境变量（覆盖配置文件）：
  RB_LISTEN, RB_BASE_URL, RB_DATA_DIR, RB_USER, RB_PASSWORD_HASH,
  RB_STATIC_TOKEN, RB_AUTH_DISABLED, RB_ALLOW_ANON_INITIALIZE,
  RB_LOG_LEVEL, RB_LOG_FORMAT
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	// 在分发之前统一认：hash-password、gen-token 会把它当普通参数，照样执行。
	if len(args) > 0 && slices.Contains([]string{"-h", "-help", "--help"}, args[0]) {
		cmd = "help"
	}
	switch cmd {
	case "serve":
		return cmdServe(args)
	case "hash-password":
		return cmdHashPassword(args)
	case "gen-token":
		fmt.Println(idgen.Secret(32))
		return nil
	case "check-policy":
		return cmdCheckPolicy(args)
	case "clients":
		return cmdClients(args)
	case "version":
		fmt.Printf("runabout %s\n", app.Version)
		fmt.Println("Copyright (C) 2026 noir017")
		fmt.Println("License AGPL-3.0-or-later: GNU AGPL version 3 or later <https://gnu.org/licenses/agpl.html>")
		fmt.Println("源码: " + config.DefaultSourceURL)
		return nil
	case "help":
		fmt.Print(usage)
		return nil
	default:
		fmt.Print(usage)
		return fmt.Errorf("未知子命令 %q", cmd)
	}
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	cfgPath := fs.String("c", "", "配置文件路径（YAML）；不指定则全部用默认值加环境变量")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return app.Run(resolveConfigPath(*cfgPath))
}

// resolveConfigPath 按 -c、RB_CONFIG、/etc/runabout/config.yaml 的顺序找配置文件。
func resolveConfigPath(flagValue string) string {
	if flagValue != "" {
		return flagValue
	}
	if p := os.Getenv("RB_CONFIG"); p != "" {
		return p
	}
	if _, err := os.Stat("/etc/runabout/config.yaml"); err == nil {
		return "/etc/runabout/config.yaml"
	}
	return ""
}

// cmdClients 列出或吊销 OAuth 客户端，服务运行时也能用。
func cmdClients(args []string) error {
	fs := flag.NewFlagSet("clients", flag.ContinueOnError)
	cfgPath := fs.String("c", "", "配置文件路径；不指定则按 serve 的顺序查找")
	// flag 遇到第一个非选项参数就停，这里接着解析，-c 写在 revoke 前后都行。
	var pos []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if rest = fs.Args(); len(rest) == 0 {
			break
		}
		pos, rest = append(pos, rest[0]), rest[1:]
	}
	if len(pos) > 0 && (pos[0] != "revoke" || len(pos) != 2) {
		return errors.New("用法: runabout clients [-c 配置文件] [revoke <客户端 id>]")
	}
	cfg, err := config.Load(resolveConfigPath(*cfgPath))
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return revokeClient(cfg, pos[1])
	}
	return listClients(cfg)
}

// revokeClient 请服务吊销一个客户端，并等它确认生效。
func revokeClient(cfg *config.Config, id string) error {
	c, err := auth.RequestRevoke(cfg.Server.DataDir, id, cfg.Auth.Users)
	if err != nil {
		return err
	}
	name := fmt.Sprintf("%s（%s，备注 %s）", c.ID, orDash(c.Name), orDash(c.Label))
	if !auth.WaitRevoked(cfg.Server.DataDir, c.ID, 5*time.Second) {
		return fmt.Errorf("已记下对 %s 的吊销，但 5 秒内没有服务来处理：服务没在运行的话，下次启动时生效；"+
			"正在运行的话，它的版本太旧或用的是别的 data_dir，令牌仍然有效", name)
	}
	fmt.Printf("已吊销 %s，它的令牌立即失效。要再用，得在客户端那边删掉连接器重新添加。\n", name)
	return nil
}

// listClients 列出已注册的客户端，按最近调用排序。只读。
func listClients(cfg *config.Config) error {
	clients, err := auth.ReadClients(cfg.Server.DataDir, cfg.Auth.Users)
	if err != nil {
		return err
	}
	lastUse := map[string]time.Time{}
	if cfg.Audit.Enabled && cfg.Audit.File != "" {
		if lastUse, err = audit.LastToolCalls(cfg.Audit.File); err != nil {
			fmt.Fprintf(os.Stderr, "警告：读审计日志没读完，最近调用时间可能不全: %v\n", err)
		}
	}
	sort.SliceStable(clients, func(i, j int) bool {
		a, b := lastUse[clients[i].ID], lastUse[clients[j].ID]
		if !a.Equal(b) {
			return a.After(b)
		}
		return clients[i].CreatedAt.After(clients[j].CreatedAt)
	})

	stamp := func(t time.Time) string {
		if t.IsZero() {
			return "-"
		}
		return t.Local().Format("2006-01-02 15:04")
	}
	rows := [][]string{{"客户端", "名称", "备注", "来源", "最近调用", "令牌到期", "注册于"}}
	for _, c := range clients {
		expires := stamp(c.TokenExpires)
		if !c.TokenExpires.IsZero() && c.TokenExpires.Before(time.Now()) {
			expires += "（已过期）"
		}
		rows = append(rows, []string{
			shortID(c.ID), orDash(c.Name), orDash(c.Label), c.Source,
			stamp(lastUse[c.ID]), expires, c.CreatedAt.Local().Format("2006-01-02"),
		})
	}
	printTable(os.Stdout, rows)
	fmt.Println("\n来源是回调地址的指纹。回调地址里带账号编号的平台，来源相同就是同一个账号；" +
		"\n所有用户共用一个回调地址的平台看不出来，只能靠备注。备注在授权页填写。")
	return nil
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// printTable 按终端显示宽度对齐（中日韩字符占两格），text/tabwriter 按字符数算会错位。
func printTable(w io.Writer, rows [][]string) {
	widths := map[int]int{}
	for _, row := range rows {
		for i, cell := range row {
			widths[i] = max(widths[i], displayWidth(cell))
		}
	}
	for _, row := range rows {
		var sb strings.Builder
		for i, cell := range row {
			sb.WriteString(cell)
			if i < len(row)-1 {
				sb.WriteString(strings.Repeat(" ", widths[i]-displayWidth(cell)+2))
			}
		}
		fmt.Fprintln(w, sb.String())
	}
}

func displayWidth(s string) int {
	n := 0
	for _, r := range s {
		switch {
		case unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul),
			r >= 0x3000 && r <= 0x303f, // 中日韩标点
			r >= 0xff01 && r <= 0xff60: // 全角符号
			n += 2
		default:
			n++
		}
	}
	return n
}

func cmdHashPassword(args []string) error {
	var pw string
	switch {
	case len(args) > 0:
		pw = args[0]
	case !term.IsTerminal(int(os.Stdin.Fd())):
		var line string
		if _, err := fmt.Scanln(&line); err != nil {
			return fmt.Errorf("从标准输入读取密码失败: %w", err)
		}
		pw = line
	default:
		fmt.Fprint(os.Stderr, "请输入密码（不回显）: ")
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return err
		}
		fmt.Fprint(os.Stderr, "再输入一次: ")
		b2, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return err
		}
		if string(b) != string(b2) {
			return errors.New("两次输入不一致")
		}
		pw = string(b)
	}
	if len(pw) < 8 {
		return errors.New("密码至少 8 位；这个口令等于服务器 shell 权限，别图省事")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(pw), 12)
	if err != nil {
		return err
	}
	fmt.Println(string(hash))
	return nil
}

func cmdCheckPolicy(args []string) error {
	fs := flag.NewFlagSet("check-policy", flag.ContinueOnError)
	cfgPath := fs.String("c", "", "配置文件路径，用于加载自定义规则")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) == 0 {
		return errors.New("用法: runabout check-policy '要检查的命令'")
	}
	command := strings.Join(rest, " ")

	// 只为加载策略而读配置：这里不需要用户和令牌，临时关掉鉴权校验。
	cfg := config.Default()
	if *cfgPath != "" {
		loaded, err := config.Load(*cfgPath)
		if err != nil {
			return err
		}
		cfg = loaded
	}
	guard, err := policy.NewShellGuard(cfg.Policy, []string{"runabout"})
	if err != nil {
		return err
	}
	v := guard.Inspect(command)
	fmt.Printf("命令: %s\n判定: %s\n", command, v.Action)
	if v.ParseError != "" {
		fmt.Printf("语法解析失败: %s\n", v.ParseError)
	}
	if len(v.Findings) == 0 {
		fmt.Println("\n没有命中任何规则，会直接执行。")
		return nil
	}
	fmt.Println(v.Explain())
	if v.Action == policy.ActionDeny {
		os.Exit(2)
	}
	if v.Action == policy.ActionConfirm {
		os.Exit(3)
	}
	return nil
}
