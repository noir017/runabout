package policy

import "testing"

// TestLiteralVarsAreSubstituted 确认同一段脚本里 VAR=字面量 的变量按真实路径判定。
func TestLiteralVarsAreSubstituted(t *testing.T) {
	g := newTestGuard(t)
	allowed := []string{
		"CFG=/srv/app/conf/config.json\ncp \"$CFG\" \"${CFG}.bak\"\nmv \"${CFG}.tmp\" \"$CFG\"",
		"set -e\nCFG=/srv/app/conf/config.json\nif command -v jq >/dev/null; then\n  cp \"$CFG\" \"${CFG}.bak\"\nfi",
		"BASE=\"/data/app/project\"\nchown -R 1000:1000 \"$BASE\"",
		"A=/srv/app\nB=\"$A/data/sub\"\nchown -R u:u \"$B\"",
		"R=/tmp/work-dir\nH=/home/user/.cache/work-home\nrm -rf \"$R\" \"$H\"",
		"export OUT=/tmp/build-out && rm -rf \"$OUT/\"",
		"cd ./app && OUT=/tmp/build-out && rm -rf \"$OUT\"",
		"MON=\"$HOME/apps/monitor\"\ncp \"$MON/a.yml\" \"$MON/a.yml.bak\"",
		"D=/tmp/scratch\nfor f in a b; do rm -rf \"$D/cache\"; done",
		"sh -c 'd=/tmp/scratch; rm -rf \"$d\"'",
		"X=/tmp/a\nexport X\nrm -rf \"$X\"",
	}
	for _, cmd := range allowed {
		if v := g.Inspect(cmd); v.Blocked() {
			t.Errorf("字面量赋值的变量本应代入后放行: %q\n%s", cmd, v.Explain())
		}
	}
}

// TestLiteralVarsStillCatchDanger 确认代入后危险路径照拦，取值不确定时照旧确认。
func TestLiteralVarsStillCatchDanger(t *testing.T) {
	g := newTestGuard(t)
	cases := []struct {
		cmd  string
		want Action
	}{
		{"D=/\nrm -rf \"$D\"", ActionDeny},
		{"D=/etc; rm -rf \"$D\"", ActionDeny},
		{"T=/\nrm -rf \"$T\"/*", ActionDeny},
		{"T=\nrm -rf \"$T/\"", ActionDeny},
		{"P=/; chmod -R 777 $P", ActionDeny},
		{"true && X=/ && rm -rf \"$X\"", ActionDeny},
		{"D=/\nbash -c \"rm -rf $D\"", ActionDeny},
		{"D=/etc\nssh backup-host \"rm -rf $D\"", ActionDeny},
		{"D=/home/someoneelse\nrm -rf \"$D\"", ActionConfirm},
		{"D=/etc/nginx\ncp ./nginx.conf \"$D/\"", ActionConfirm},
		// 取值不确定：照旧确认。
		{"DIR=$(mktemp -d)\nrm -rf \"$DIR\"", ActionConfirm},
		{"W=/tmp/work-$$\nrm -rf \"$W\"", ActionConfirm},
		{"X=/tmp/a\nX=$(pwd)\nrm -rf \"$X\"", ActionConfirm},
		{"rm -rf \"$X\"\nX=/tmp/a", ActionConfirm},
		{"X=/tmp/a\nfalse && X=/tmp/b\nrm -rf \"$X\"", ActionConfirm},
		{"X=/tmp/a\nfalse || X=/tmp/b\nrm -rf \"$X\"", ActionConfirm},
		{"X=/tmp/a\nfor X in a b; do :; done\nrm -rf \"$X\"", ActionConfirm},
		{"X=/tmp/a\nif true; then X=/; fi\nrm -rf \"$X\"", ActionConfirm},
		{"X=/tmp/a\n( X=/ )\nrm -rf \"$X\"", ActionConfirm},
		{"X=/tmp/a\nread X\nrm -rf \"$X\"", ActionConfirm},
		{"X=/tmp/a\nsource ./env.sh\nrm -rf \"$X\"", ActionConfirm},
		{"X=/tmp/a\neval \"$CMD\"\nrm -rf \"$X\"", ActionConfirm},
		{"X=/tmp/a\n: ${X:=/}\nrm -rf \"$X\"", ActionConfirm},
		{"X=/tmp/a\nf() { rm -rf \"$X\"; }\nX=/\nf", ActionConfirm},
		{"X=/tmp/a\nX=/ true\nrm -rf \"$X\"", ActionConfirm},
		{"declare -u X=/tmp/a\nrm -rf \"$X\"", ActionConfirm},
		{"X='/ /tmp'\nrm -rf $X", ActionConfirm},
		{"X=/tmp/a\nIFS=/\nrm -rf $X", ActionConfirm},
		{"X=/tmp/a & rm -rf \"$X\"", ActionConfirm},
	}
	for _, tc := range cases {
		if v := g.Inspect(tc.cmd); v.Action != tc.want {
			t.Errorf("%q 本应为 %s，实际 %s\n%s", tc.cmd, tc.want, v.Action, v.Explain())
		}
	}
}
