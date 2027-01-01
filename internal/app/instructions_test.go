package app

import (
	"strings"
	"testing"

	"github.com/noir017/runabout/internal/tools"
)

func TestInstructionsUseSharedConfirmRule(t *testing.T) {
	for name, text := range map[string]string{"单机": singleInstructions, "多机": fleetInstructions} {
		if !strings.Contains(text, tools.ConfirmRule) {
			t.Errorf("%s说明没写确认规则:\n%s", name, text)
		}
	}
	if strings.Contains(singleInstructions, "servers") {
		t.Error("单机模式没有 servers 工具，说明里不该提")
	}
}
