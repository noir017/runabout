package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDecodeArgsAcceptsNumericStrings 确认整数字段收到数字字符串时按数字接受。
func TestDecodeArgsAcceptsNumericStrings(t *testing.T) {
	type inner struct {
		Depth uint `json:"depth"`
	}
	type args struct {
		inner
		Path   string `json:"path"`
		Limit  int    `json:"limit"`
		Offset *int   `json:"offset"`
		Name   string `json:"name"`
	}
	var a args
	raw := `{"path":"a.txt","Limit":"200","offset":" -3 ","depth":"2","name":"42"}`
	if err := decodeArgs(json.RawMessage(raw), &a); err != nil {
		t.Fatalf("数字字符串应被接受: %v", err)
	}
	if a.Limit != 200 || a.Offset == nil || *a.Offset != -3 || a.Depth != 2 || a.Path != "a.txt" || a.Name != "42" {
		t.Errorf("解析结果不对: %+v offset=%v", a, a.Offset)
	}

	for _, bad := range []string{
		`{"limit":"abc"}`,
		`{"limit":"1.5"}`,
		`{"limit":""}`,
		`{"depth":"-1"}`,
		`{"limit":true}`,
	} {
		var b args
		err := decodeArgs(json.RawMessage(bad), &b)
		if err == nil || !strings.Contains(err.Error(), "参数格式不正确") {
			t.Errorf("%s 应报参数格式不正确，实际 %v", bad, err)
		}
	}
}

func TestReadAcceptsNumericStringLimit(t *testing.T) {
	d, dir := newTestDeps(t)
	p := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(p, []byte("l1\nl2\nl3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, isErr := call(t, &readTool{d: d}, map[string]any{"path": p, "offset": "2", "limit": "1"})
	if isErr || !strings.Contains(out, "l2") || strings.Contains(out, "l3") {
		t.Errorf("offset/limit 传字符串也应生效: isErr=%v %s", isErr, out)
	}
}
