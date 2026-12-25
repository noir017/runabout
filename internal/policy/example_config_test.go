package policy

import (
	"slices"
	"testing"

	"github.com/noir017/runabout/internal/config"
)

// 照抄示例配置不能比默认值少挡东西：这两个列表一写就整体替换默认值，
// 示例里抄一份，以后默认值加了新条目，照抄的人就漏了。
func TestExampleConfigKeepsDefaultDenyPaths(t *testing.T) {
	cfg, err := config.Load("../../configs/config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	def := config.Default().Policy
	for name, lists := range map[string][2][]string{
		"read_deny_paths":  {def.ReadDenyPaths, cfg.Policy.ReadDenyPaths},
		"write_deny_paths": {def.WriteDenyPaths, cfg.Policy.WriteDenyPaths},
	} {
		for _, p := range lists[0] {
			if !slices.Contains(lists[1], p) {
				t.Errorf("示例配置的 %s 少了默认值里的 %s", name, p)
			}
		}
	}
}
