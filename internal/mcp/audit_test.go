package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

type recordingAuditor struct {
	nopAuditor
	extra *CallAudit
}

func (r *recordingAuditor) ToolCall(_ Principal, _, _ string, _ json.RawMessage, _ bool, _ string,
	_ time.Duration, extra *CallAudit) {
	r.extra = extra
}

type auditedTool struct{}

func (auditedTool) Definition() ToolDef { return ToolDef{Name: "audited"} }

func (auditedTool) Call(*CallContext, json.RawMessage) (*CallToolResult, error) {
	res := Text("done")
	res.Audit = &CallAudit{ExitCode: Ptr(7), Backgrounded: true, ProcessID: "ab12cd34"}
	return res, nil
}

// 工具附带的审计细节要交给审计器，但不能出现在发给客户端的结果里。
func TestCallAuditReachesAuditorOnly(t *testing.T) {
	s := NewServer(Implementation{Name: "t"}, nil, nil)
	rec := &recordingAuditor{}
	s.SetAuditor(rec)
	s.Register(auditedTool{})
	resp := s.Dispatch(context.Background(), "sess", ProtocolLatest, &Message{
		JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "tools/call",
		Params: json.RawMessage(`{"name":"audited","arguments":{}}`),
	})
	if rec.extra == nil || *rec.extra.ExitCode != 7 || !rec.extra.Backgrounded || rec.extra.ProcessID != "ab12cd34" {
		t.Fatalf("审计器应收到工具附带的细节: %+v", rec.extra)
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "ab12cd34") || strings.Contains(string(raw), "Backgrounded") {
		t.Errorf("审计细节不应发给客户端: %s", raw)
	}
}
