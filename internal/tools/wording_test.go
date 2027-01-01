package tools

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/noir017/runabout/internal/config"
	"github.com/noir017/runabout/internal/mcp"
	"github.com/noir017/runabout/internal/upstream"
)

// hiddenTools 是保留实现但不开放的工具。
func hiddenTools(d *Deps) []mcp.Handler {
	return []mcp.Handler{&writeTool{d: d}, &listDirTool{d: d}, &shellListTool{d: d}}
}

func mentions(text, tool string) bool {
	return regexp.MustCompile(`(^|[^A-Za-z0-9_])` + tool + `($|[^A-Za-z0-9_])`).MatchString(text)
}

// ownWords 收集参数 schema 里的参数名和枚举值：project_mcp 的 query、servers 说的是它自己的参数，不是工具。
func ownWords(v any, out map[string]bool) {
	switch v := v.(type) {
	case []any:
		for _, x := range v {
			ownWords(x, out)
		}
	case map[string]any:
		if props, ok := v["properties"].(map[string]any); ok {
			for name := range props {
				out[name] = true
			}
		}
		if enum, ok := v["enum"].([]any); ok {
			for _, x := range enum {
				if s, ok := x.(string); ok {
					out[s] = true
				}
			}
		}
		for _, x := range v {
			ownWords(x, out)
		}
	}
}

// 说明里让模型去用一个没开放的工具，它照做只会失败。
func TestDescriptionsMentionOnlyOpenTools(t *testing.T) {
	single := func(t *testing.T) *Deps { d, _ := newTestDeps(t); return d }
	fleet := func(t *testing.T) *Deps { d, _ := newFleetDeps(t, config.Fleet{}); return d }
	everything := func(d *Deps) *Deps {
		d.Cfg.Tools.Query.Enabled = true
		d.Cfg.Extensions.Skill.Enabled = true
		d.Cfg.Extensions.FleetherdTask.Enabled = true
		d.ProjectMCP = upstream.NewProjectPool(config.ProjectMCP{Enabled: true}, nil, d.Log)
		return d
	}
	all := everything(fleet(t))
	var known []string
	for _, h := range append(All(all), hiddenTools(all)...) {
		known = append(known, h.Definition().Name)
	}
	for _, name := range []string{"servers", "query", "project_mcp", "skill", "fleetherd_task", "list_dir"} {
		if !slices.Contains(known, name) {
			t.Fatalf("没收集到 %s，下面的检查会漏掉它: %v", name, known)
		}
	}

	for name, d := range map[string]*Deps{
		"单机默认": single(t), "多机默认": fleet(t), "单机全开": everything(single(t)), "多机全开": all,
	} {
		handlers := All(d)
		open := map[string]bool{}
		for _, h := range handlers {
			open[h.Definition().Name] = true
		}
		for _, h := range handlers {
			def := h.Definition()
			raw, err := json.Marshal(def.InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			var schema any
			_ = json.Unmarshal(raw, &schema)
			own := map[string]bool{}
			ownWords(schema, own)
			for _, tool := range known {
				if !open[tool] && !own[tool] && mentions(def.Description+"\n"+string(raw), tool) {
					t.Errorf("%s：%s 的说明提到了没开放的 %s", name, def.Name, tool)
				}
			}
		}
	}
}

// 报错、返回和服务说明没法逐条触发，直接查源码里的字符串：除了工具名自己，都不该出现不开放的工具。
// write 也是普通英文词（命令名、选项名），在这里分不清，只由上面那条管。
func TestMessagesDoNotMentionHiddenTools(t *testing.T) {
	d, _ := newTestDeps(t)
	var hidden []string
	for _, h := range hiddenTools(d) {
		if name := h.Definition().Name; name != "write" {
			hidden = append(hidden, name)
		}
	}
	files := 0
	err := filepath.WalkDir("..", func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		files++
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, _ := strconv.Unquote(lit.Value)
			for _, tool := range hidden {
				if s != tool && mentions(s, tool) {
					t.Errorf("%s 提到了没开放的 %s: %s", fset.Position(lit.Pos()), tool, truncate(s, 120))
				}
			}
			return true
		})
		return nil
	})
	if err != nil || files < 50 {
		t.Fatalf("没扫全源码: files=%d err=%v", files, err)
	}
}

func TestReadDirectoryPointsToOpenTools(t *testing.T) {
	d, dir := newTestDeps(t)
	out, isErr := call(t, &readTool{d: d}, map[string]any{"path": dir})
	if !isErr || !strings.Contains(out, "shell 的 ls") || !strings.Contains(out, "glob") {
		t.Errorf("读目录应指向 shell 的 ls 和 glob: %s", out)
	}
}

// 二次确认的规则只有一份，各处说法不能对不上。
func TestConfirmRuleSameEverywhere(t *testing.T) {
	d, _ := newTestDeps(t)
	d.ProjectMCP = upstream.NewProjectPool(config.ProjectMCP{Enabled: true}, nil, d.Log)
	for _, h := range []mcp.Handler{&shellTool{d: d}, &projectMCPTool{d: d}} {
		if def := h.Definition(); !strings.Contains(def.Description, ConfirmRule) {
			t.Errorf("%s 的说明没写确认规则:\n%s", def.Name, def.Description)
		}
	}
	out, isErr := call(t, &shellTool{d: d}, map[string]any{"command": "rm -rf ./*"})
	if !isErr || !strings.Contains(out, ConfirmRule) || !strings.Contains(out, "confirm_token = ") {
		t.Errorf("被拦时应给出同一条规则和令牌:\n%s", out)
	}
}
