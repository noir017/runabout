package policy

import "testing"

// TestStdinScriptIsInspected 确认标准输入被当脚本执行时，内容和命令一样过规则；只当数据时不管。
func TestStdinScriptIsInspected(t *testing.T) {
	g := newTestGuard(t)
	cases := []struct {
		cmd, stdin string
		want       Action
	}{
		{"bash", "rm -rf /etc", ActionDeny},
		{"sh -", "rm -rf /etc", ActionDeny},
		{"bash -s -- --yes", "rm -rf /etc", ActionDeny},
		{"bash -eux -o pipefail", "ls\nrm -rf /etc\n", ActionDeny},
		{"bash /dev/stdin", "rm -rf /etc", ActionDeny},
		{". /dev/stdin", "rm -rf /etc", ActionDeny},
		{"sudo -u root sh", "rm -rf /etc", ActionDeny},
		{"su root", "rm -rf /etc", ActionDeny},
		{"cd /tmp && bash", "rm -rf /etc", ActionDeny},
		{"ssh web1 bash", "rm -rf /etc", ActionDeny},
		{"ssh web1", "rm -rf /etc", ActionDeny},
		{"bash", ":(){ :|:& };:", ActionDeny},
		{"docker exec -i web sh", "rm -rf /etc", ActionConfirm},
		{"bash", "cd ~/.ssh\ncat id_rsa", ActionConfirm},
		// 语法不全 bash 也会先执行前面几行
		{"bash", "rm -rf /tmp/build/x\nfi\n", ActionConfirm},
		{"bash", "ls -la\nuptime\n", ActionAllow},
		// 有脚本文件或 -c 时标准输入只是数据
		{"bash ./run.sh", "rm -rf /etc", ActionAllow},
		{"bash -c 'cat > notes.txt'", "rm -rf /etc", ActionAllow},
		{"cat > notes.txt", "rm -rf /etc", ActionAllow},
		{"ssh web1 'cat > notes.txt'", "rm -rf /etc", ActionAllow},
		{"python3 ./parse.py", "rm -rf /etc", ActionAllow},
	}
	for _, tc := range cases {
		v := g.InspectRequest(ShellRequest{Command: tc.cmd, Stdin: tc.stdin})
		if v.Action != tc.want {
			t.Errorf("%q + stdin %q 本应为 %s，实际 %s\n%s", tc.cmd, tc.stdin, tc.want, v.Action, v.Explain())
		}
	}
}
