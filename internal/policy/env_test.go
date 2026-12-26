package policy

import "testing"

// 随调用传进来的环境变量取值是知道的，命令里引用到它就该按真实取值判断。
func TestEnvValuesAreInspected(t *testing.T) {
	g := newTestGuard(t)
	for _, tc := range []struct {
		cmd  string
		env  map[string]string
		want Action
	}{
		{`cat "$F"`, map[string]string{"F": "/root/.ssh/id_rsa"}, ActionConfirm},
		{`rm -rf "$D"/nginx`, map[string]string{"D": "/etc"}, ActionConfirm},
		{`rm -rf "$D"`, map[string]string{"D": "/etc"}, ActionDeny},
		{`$C`, map[string]string{"C": "reboot"}, ActionConfirm},
		{`bash -c 'cat "$F"'`, map[string]string{"F": "/etc/shadow"}, ActionConfirm},
		{`find . -name x -exec sh -c 'rm -rf $D/' \;`, map[string]string{"D": "/usr"}, ActionDeny},
		{`echo "$S" | bash`, map[string]string{"S": "rm -rf /etc"}, ActionDeny},
		{`bash -c "$S"`, map[string]string{"S": "rm -rf /etc"}, ActionDeny},
		// 取值看着没事也不放松原来的判定
		{`rm -rf "$D"`, map[string]string{"D": "/srv/app/build"}, ActionConfirm},
		{`bash -c "$S"`, map[string]string{"S": "ls"}, ActionConfirm},
		// 远端、容器里拿不到这个变量；命令自己改过的以命令为准
		{`ssh web1 'cat "$F"'`, map[string]string{"F": "/etc/shadow"}, ActionAllow},
		{`F=./a.txt; cat "$F"`, map[string]string{"F": "/etc/shadow"}, ActionAllow},
		{`for F in *.txt; do cat "$F"; done`, map[string]string{"F": "/etc/shadow"}, ActionAllow},
		{`cat "$F"`, map[string]string{"F": "./notes.md"}, ActionAllow},
		{`make deploy`, map[string]string{"ENV": "prod"}, ActionAllow},
	} {
		if v := g.InspectRequest(ShellRequest{Command: tc.cmd, Env: tc.env}); v.Action != tc.want {
			t.Errorf("%q 带 %v 本应为 %s，实际 %s\n%s", tc.cmd, tc.env, tc.want, v.Action, v.Explain())
		}
	}
	// 脚本来自 stdin 时也一样。
	v := g.InspectRequest(ShellRequest{Command: "bash", Stdin: `cat "$F"`, Env: map[string]string{"F": "/etc/shadow"}})
	if v.Action != ActionConfirm {
		t.Errorf("stdin 脚本里引用的 env 没有检查到，实际 %s", v.Action)
	}
}
