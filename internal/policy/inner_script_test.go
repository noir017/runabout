package policy

import (
	"strings"
	"testing"
)

// 换个写法交给 shell 执行的脚本，和直接写出来一样过规则。
func TestScriptsHandedToShellAreInspected(t *testing.T) {
	checkVerdicts(t, map[string]Action{
		// eval 的参数就是脚本
		`eval 'rm -rf /etc'`:                  ActionDeny,
		`eval rm -rf /etc`:                    ActionDeny,
		`eval -- "ls; reboot"`:                ActionConfirm,
		`bash -c "eval 'rm -rf /etc'"`:        ActionDeny,
		`sudo sh -c "eval 'cat /etc/shadow'"`: ActionConfirm,
		`eval 'cd /srv/app && git pull'`:      ActionAllow,
		// 别名：dash、ash 总会展开，bash 打开 expand_aliases 后也会
		"alias x='rm -rf /etc'\nx": ActionDeny,
		`alias ll='ls -l' g=git`:   ActionAllow,
		`alias`:                    ActionAllow,
		`alias rm='rm -i' && ls /`: ActionAllow,
		// -c 之后还可以有选项，脚本是选项后面的第一个词
		`bash -c -e 'rm -rf /etc'`:                    ActionDeny,
		`bash -c -- 'rm -rf /etc'`:                    ActionDeny,
		`bash -co pipefail 'rm -rf /etc'`:             ActionDeny,
		`bash --norc -c -x 'rm -rf /etc' name`:        ActionDeny,
		`bash -o pipefail -c 'make test | tee a.log'`: ActionAllow,
		`bash -c 'echo "$1"' _ 'rm -rf /etc'`:         ActionAllow,
		// $'…' 里的转义
		`bash -c $'cd /tmp\nrm -rf /etc'`:             ActionDeny,
		`$'\x72m' -rf /etc`:                           ActionDeny,
		`rm -rf $'/\145tc'`:                           ActionDeny,
		`cat $'/etc/\u0073hadow'`:                     ActionConfirm,
		`bash -c $'cat /etc/shad\\\now'`:              ActionConfirm,
		`printf $'a\tb\n'`:                            ActionAllow,
		`grep $'\t' notes.txt`:                        ActionAllow,
		`bash -c $'cd /srv/app\ngit pull\n'`:          ActionAllow,
		`IFS=$'\n'; for f in $(ls); do echo $f; done`: ActionAllow,
		// 只开一个 shell、没写命令时，标准输入就是脚本
		"sudo -i <<EOF\nrm -rf /etc\nEOF":       ActionDeny,
		"sudo -s <<< 'rm -rf /etc'":             ActionDeny,
		"sudo -u root --login <<< 'reboot'":     ActionConfirm,
		"doas -s <<< 'rm -rf /etc'":             ActionDeny,
		"sudo -v <<< 'rm -rf /etc'":             ActionAllow,
		"sudo -S -v <<< 'my password'":          ActionAllow,
		"sudo -i <<EOF\ncd /srv/app\nmake\nEOF": ActionAllow,
	})
}

// 套得再多层也要看到底；深到不再往下看的，要求确认而不是放行。
func TestDeeplyNestedScripts(t *testing.T) {
	nest := func(cmd string, layers int) string {
		for range layers {
			cmd = "bash -c " + quoteArgs([]string{cmd})
		}
		return cmd
	}
	g := newTestGuard(t)
	for layers := 1; layers <= 8; layers++ {
		if v := g.Inspect(nest("rm -rf /etc", layers)); !v.Blocked() {
			t.Errorf("套了 %d 层就放行了", layers)
		}
	}
	for layers := 1; layers <= 5; layers++ {
		if v := g.Inspect(nest("rm -rf /etc", layers)); v.Action != ActionDeny {
			t.Errorf("套了 %d 层应当拒绝，实际 %s", layers, v.Action)
		}
		if v := g.Inspect(nest("ls -l", layers)); v.Blocked() {
			t.Errorf("套了 %d 层的 ls 不该拦：%s", layers, v.Explain())
		}
	}
	if v := g.Inspect(nest("ls -l", 8)); v.Action != ActionConfirm || !strings.Contains(v.Explain(), "eval-dynamic") {
		t.Errorf("看不到底的应当要求确认，实际 %s", v.Explain())
	}
}
