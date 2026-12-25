// Package tools 实现暴露给 agent 的基础工具集：shell、文件读写、
// edit、apply_patch、search、glob、list_dir。
package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/noir017/runabout/internal/audit"
	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/fleet"
	"github.com/noir017/runabout/internal/mcp"
	"github.com/noir017/runabout/internal/media"
	"github.com/noir017/runabout/internal/policy"
	"github.com/noir017/runabout/internal/upstream"
)

// Deps 是所有工具共享的依赖。
type Deps struct {
	Cfg     *config.Config
	Paths   *policy.PathGuard
	Shell   *policy.ShellGuard
	Confirm *policy.ConfirmStore
	Audit   *audit.Logger
	Procs   *ProcManager
	Fleet   *fleet.Fleet
	// Upstreams 是可选的上游 MCP 透传管理器；未配置 upstreams 时为 nil。
	Upstreams *upstream.Manager
	// ProjectMCP 是可选的按目录 .mcp.json 动态代理连接池；未启用时为 nil。
	ProjectMCP *upstream.ProjectPool
	// Media 是可选的临时媒体仓库；仅 tools.fs.image_url.enabled 时非 nil，
	// 此时 read 才暴露 image_url 参数。
	Media *media.Store
	// SpillDir 可选覆盖超限输出落盘目录；留空使用 fleet.DefaultSpillDir()。
	SpillDir string
	Log      *slog.Logger

	// files 让同一个文件的改动排队。
	files fileLocks

	localOnce  sync.Once
	localFleet *fleet.Fleet
}

// All 按配置构造全部启用的工具。
func All(d *Deps) []mcp.Handler {
	candidates := []mcp.Handler{
		// 默认只暴露 8 个核心 Agent 工具；配了 fleet.hosts 再加 servers。
		// write / list_dir / shell_list 保留实现，但不进入 MCP tool surface，
		// 避免重复能力增加模型的选择负担。
		&shellTool{d: d},
		&shellOutputTool{d: d},
		&shellKillTool{d: d},
		&readTool{d: d, sem: make(chan struct{}, imageConcurrency(d.Cfg))},
		&editTool{d: d},
		&applyPatchTool{d: d},
		&searchTool{d: d},
		&globTool{d: d},
	}
	if d.fleetEnabled() {
		candidates = append(candidates, &serversTool{d: d})
	}
	if d.Cfg.Tools.Query.Enabled {
		candidates = append(candidates, &queryTool{d: d})
	}
	candidates = append(candidates, extensionTools(d)...)
	candidates = append(candidates, upstreamTools(d)...)
	if d.ProjectMCP != nil {
		candidates = append(candidates, &projectMCPTool{d: d})
	}
	out := make([]mcp.Handler, 0, len(candidates))
	for _, h := range candidates {
		if d.Cfg.IsToolDisabled(h.Definition().Name) {
			d.Log.Info("工具已按配置关闭", "tool", h.Definition().Name)
			continue
		}
		out = append(out, h)
	}
	return out
}

// decodeArgs 解析工具参数。为了让模型能自我纠错，错误信息里带上原始参数片段。
// 整数字段收到数字字符串（如 limit:"200"）时按数字接受，模型常这么传。
// 不认识的参数名报错并列出可用的：静默忽略的话，写错的 workdir、超时就悄悄不生效了。
func decodeArgs(raw json.RawMessage, v any) error {
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	raw, err := checkArgNames(raw, v)
	if err != nil {
		return err
	}
	err = json.Unmarshal(raw, v)
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) {
		if fixed, ok := intStringsToNumbers(raw, v); ok {
			err = json.Unmarshal(fixed, v)
		}
	}
	if err != nil {
		return fmt.Errorf("参数格式不正确: %w（收到 %s）", err, truncate(string(raw), 300))
	}
	return nil
}

// checkArgNames 检查顶层对象里有没有 v 不认识的键。cwd 是 workdir 的常见叫法，有 workdir 的工具
// 收到它就改写过去；两个都给时说不准要哪个，仍当写错。
func checkArgNames(raw json.RawMessage, v any) (json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return raw, nil // 不是对象，留给后面的解析报错
	}
	known := jsonFieldNames(reflect.TypeOf(v))
	has := func(list []string, name string) bool { // encoding/json 匹配键名不分大小写
		return slices.ContainsFunc(list, func(k string) bool { return strings.EqualFold(k, name) })
	}
	given := slices.Sorted(maps.Keys(obj))
	if val, ok := obj["cwd"]; ok && !has(known, "cwd") && has(known, "workdir") && !has(given, "workdir") {
		delete(obj, "cwd")
		obj["workdir"] = val
		fixed, err := json.Marshal(obj)
		if err != nil {
			return raw, nil
		}
		raw, given = fixed, slices.Sorted(maps.Keys(obj))
	}
	unknown := slices.DeleteFunc(given, func(k string) bool { return has(known, k) })
	if len(unknown) == 0 {
		return raw, nil
	}
	return nil, fmt.Errorf("不认识的参数：%s；没有执行。可用的参数：%s",
		truncate(strings.Join(unknown, "、"), 200), strings.Join(known, "、"))
}

// jsonFieldNames 按声明顺序列出结构体（含内嵌结构体）的 JSON 键名。
func jsonFieldNames(t reflect.Type) []string {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil || t.Kind() != reflect.Struct {
		return nil
	}
	var names []string
	for _, f := range reflect.VisibleFields(t) {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" || !f.IsExported() || (f.Anonymous && name == "") {
			continue
		}
		if name == "" {
			name = f.Name
		}
		names = append(names, name)
	}
	return names
}

// intStringsToNumbers 把顶层对象里对应整数字段、内容是整数的字符串值改写成数字。
// 没有可改的返回 false。
func intStringsToNumbers(raw json.RawMessage, v any) (json.RawMessage, bool) {
	intKeys := intFieldKeys(reflect.TypeOf(v))
	if len(intKeys) == 0 {
		return nil, false
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return nil, false
	}
	changed := false
	for k, val := range obj {
		var s string
		if len(val) == 0 || val[0] != '"' || json.Unmarshal(val, &s) != nil {
			continue
		}
		signed, ok := intKeys[strings.ToLower(k)] // encoding/json 匹配键名不分大小写
		if !ok {
			continue
		}
		s = strings.TrimSpace(s)
		if signed {
			n, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				continue
			}
			obj[k] = json.RawMessage(strconv.FormatInt(n, 10))
		} else {
			n, err := strconv.ParseUint(s, 10, 64)
			if err != nil {
				continue
			}
			obj[k] = json.RawMessage(strconv.FormatUint(n, 10))
		}
		changed = true
	}
	if !changed {
		return nil, false
	}
	fixed, err := json.Marshal(obj)
	return fixed, err == nil
}

// intFieldKeys 列出结构体（含内嵌结构体）里整数类型字段的 JSON 键名（小写），
// 值表示是否有符号。
func intFieldKeys(t reflect.Type) map[string]bool {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil || t.Kind() != reflect.Struct {
		return nil
	}
	keys := map[string]bool{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" || (!f.IsExported() && !f.Anonymous) {
			continue
		}
		ft := f.Type
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if f.Anonymous && name == "" && ft.Kind() == reflect.Struct {
			for k, signed := range intFieldKeys(ft) {
				keys[k] = signed
			}
			continue
		}
		if name == "" {
			name = f.Name
		}
		switch ft.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			keys[strings.ToLower(name)] = true
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			keys[strings.ToLower(name)] = false
		}
	}
	return keys
}

// ---------- JSON Schema 小工具 ----------

func schema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	} else {
		s["required"] = []string{}
	}
	s["additionalProperties"] = false
	return s
}

func strProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

func intProp(desc string, min, max int) map[string]any {
	p := map[string]any{"type": "integer", "description": desc}
	if min != 0 || max != 0 {
		p["minimum"] = min
		if max != 0 {
			p["maximum"] = max
		}
	}
	return p
}

func boolProp(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

func enumProp(desc string, vals ...string) map[string]any {
	return map[string]any{"type": "string", "description": desc, "enum": vals}
}

func arrProp(desc string, item map[string]any) map[string]any {
	return map[string]any{"type": "array", "description": desc, "items": item}
}

// ---------- 文本处理 ----------

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// 按 rune 边界截断，避免把多字节字符切一半。
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// truncateMiddle 保留头尾、省略中间，适合日志这类"开头和结尾都重要"的输出。
func truncateMiddle(s string, limit int) (string, bool) {
	if limit <= 0 || len(s) <= limit {
		return s, false
	}
	head := limit / 2
	tail := limit - head
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	start := len(s) - tail
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	omitted := len(s) - head - (len(s) - start)
	return fmt.Sprintf("%s\n\n…（中间省略 %d 字节）…\n\n%s", s[:head], omitted, s[start:]), true
}

// section 生成 "--- 标题 ---" 分段，内容为空时给出明确提示。
func section(title, body string) string {
	body = strings.TrimRight(body, "\n")
	if body == "" {
		return fmt.Sprintf("--- %s ---\n(空)", title)
	}
	return fmt.Sprintf("--- %s ---\n%s", title, body)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
