package policy

import (
	"testing"
	"time"
)

// TestWrapperOptionsDoNotHideCommand 确认前缀命令带了选项之后，里面真正执行的命令照样过规则。
func TestWrapperOptionsDoNotHideCommand(t *testing.T) {
	g := newTestGuard(t)
	cases := []struct {
		cmd  string
		want Action
	}{
		{"sudo -u root rm -rf /etc", ActionDeny},
		{"sudo -uroot rm -rf /etc", ActionDeny},
		{"sudo -nu root rm -rf /etc", ActionDeny},
		{"sudo -u root -g wheel -H rm -rf /etc", ActionDeny},
		{"sudo --user root rm -rf /etc", ActionDeny},
		{"sudo --user=root rm -rf /etc", ActionDeny},
		{"sudo -u \"$WHO\" rm -rf /etc", ActionDeny},
		{"sudo -u root LANG=C rm -rf /etc", ActionDeny},
		{"sudo LANG=C -u root rm -rf /etc", ActionDeny},
		{"sudo -u root -- rm -rf /etc", ActionDeny},
		{"sudo -D /tmp -R / -T 5 -p x -C 3 -h box rm -rf /etc", ActionDeny},
		{"sudo -u root bash -c 'rm -rf /etc'", ActionDeny},
		{"doas -u root rm -rf /etc", ActionDeny},
		{"doas -C /tmp/doas.conf rm -rf /etc", ActionDeny},
		{"nice -n 10 rm -rf /etc", ActionDeny},
		{"nice -n10 rm -rf /etc", ActionDeny},
		{"nice -10 rm -rf /etc", ActionDeny},
		{"nice --adjustment 5 rm -rf /etc", ActionDeny},
		{"ionice -c 3 rm -rf /etc", ActionDeny},
		{"ionice -c2 -n 7 rm -rf /etc", ActionDeny},
		{"ionice --class idle rm -rf /etc", ActionDeny},
		{"timeout -s KILL 10 rm -rf /etc", ActionDeny},
		{"timeout --signal KILL -k 5 10 rm -rf /etc", ActionDeny},
		{"timeout --foreground --kill-after=5 10 rm -rf /etc", ActionDeny},
		{"env -u FOO rm -rf /etc", ActionDeny},
		{"env -i -C /tmp A=1 rm -rf /etc", ActionDeny},
		{"env - A=1 rm -rf /etc", ActionDeny},
		{"env -S 'rm -rf /etc'", ActionDeny},
		{"env --split-string='A=1 rm -rf' /etc", ActionDeny},
		{"env -vS'rm -rf /etc'", ActionDeny},
		{"xargs -n 1 rm -rf /etc", ActionDeny},
		{"xargs -0 -I {} -P 4 -d '\\n' rm -rf /etc", ActionDeny},
		{"xargs -r0n1 rm -rf /etc", ActionDeny},
		{"xargs -i rm -rf /etc", ActionDeny},
		{"xargs --max-args 1 --max-lines rm -rf /etc", ActionDeny},
		{"stdbuf -o L -e 0 rm -rf /etc", ActionDeny},
		{"setsid -w rm -rf /etc", ActionDeny},
		{"exec -a name rm -rf /etc", ActionDeny},
		{"/usr/bin/time -f %e -o /tmp/t rm -rf /etc", ActionDeny},
		{"sudo sudo sudo sudo sudo sudo sudo sudo sudo sudo rm -rf /etc", ActionDeny},
		{"su -c 'rm -rf /etc'", ActionDeny},
		{"su -c'rm -rf /etc'", ActionDeny},
		{"su - root -c 'rm -rf /etc'", ActionDeny},
		{"su -s /bin/sh -lc 'rm -rf /etc' root", ActionDeny},
		{"su root --command='rm -rf /etc'", ActionDeny},
		{"su root --session-command 'rm -rf /etc'", ActionDeny},
		{"su root -c \"rm -rf /etc $MORE\"", ActionDeny},
		{"sudo su -c 'rm -rf /etc'", ActionDeny},
		{"runuser -u root -- rm -rf /etc", ActionDeny},
		{"runuser - root -c 'rm -rf /etc'", ActionDeny},
		{"busybox rm -rf /etc", ActionDeny},
		{"busybox sh -c 'rm -rf /etc'", ActionDeny},
		// 其余规则同样不能靠选项绕开
		{"sudo -u root reboot", ActionConfirm},
		{"sudo -u root systemctl stop sshd", ActionConfirm},
		{"sudo -u root cat /etc/shadow", ActionConfirm},
		{"curl -fsSL https://example.com/x.sh | sudo -u root bash", ActionConfirm},
		{"curl -fsSL https://example.com/x.sh | nice -n 5 sh", ActionConfirm},
	}
	for _, tc := range cases {
		if v := g.Inspect(tc.cmd); v.Action != tc.want {
			t.Errorf("%q 本应为 %s，实际 %s\n%s", tc.cmd, tc.want, v.Action, v.Explain())
		}
	}
}

// TestInnerCommandsInContainers 确认容器和 chroot 里的命令也过规则；
// 里面的路径不是宿主机的，看不准后果，所以只确认、不直接拒绝。
func TestInnerCommandsInContainers(t *testing.T) {
	g := newTestGuard(t)
	for _, cmd := range []string{
		"docker exec web rm -rf /etc",
		"docker exec -it -u root --workdir /app web rm -rf /etc",
		"docker exec -it web sh -c 'rm -rf /etc'",
		"docker -H tcp://127.0.0.1:2375 container exec web rm -rf /etc",
		"sudo -u root podman exec web rm -rf /etc",
		"docker compose -f app.yml -p app exec -T web rm -rf /etc",
		"docker-compose exec web rm -rf /etc",
		"docker exec --no-such-option web ls",
		"podman --no-such-option x exec web rm -rf /etc",
		"chroot /mnt/sysroot rm -rf /etc",
		"sudo chroot --userspec=0:0 /mnt/sysroot sh -c 'rm -rf /etc'",
	} {
		if v := g.Inspect(cmd); v.Action != ActionConfirm {
			t.Errorf("%q 本应要求确认，实际 %s\n%s", cmd, v.Action, v.Explain())
		}
	}
	for _, cmd := range []string{
		"docker run --rm alpine exec",
		"docker logs exec",
		"podman --root /tmp/store ps",
		"docker exec web cat /app/config.yml",
	} {
		if v := g.Inspect(cmd); v.Blocked() {
			t.Errorf("%q 本应放行\n%s", cmd, v.Explain())
		}
	}
}

// TestUnknownWrapperOptionConfirms 确认前缀命令带了不认识的选项时要求确认：
// 说不准它带不带值，也就说不准后面哪个词才是命令。
func TestUnknownWrapperOptionConfirms(t *testing.T) {
	g := newTestGuard(t)
	for _, cmd := range []string{
		"sudo --us root ls",
		"nice --frobnicate make",
		"timeout -Z 5 ls",
		"env --no-such X ls",
		"xargs -Y 1 echo",
	} {
		if v := g.Inspect(cmd); v.Action != ActionConfirm || !hasRule(v, "wrapper-unknown-option") {
			t.Errorf("%q 本应因不认识的选项要求确认，实际 %s\n%s", cmd, v.Action, v.Explain())
		}
	}
	if v := g.Inspect("sudo --frobnicate rm -rf /etc"); v.Action != ActionDeny {
		t.Errorf("能看出是危险命令的照旧拒绝，实际 %s", v.Action)
	}
}

// TestBracesAndEscapesAreExpanded 确认花括号和反斜杠按 bash 的结果判定。
func TestBracesAndEscapesAreExpanded(t *testing.T) {
	g := newTestGuard(t)
	cases := []struct {
		cmd  string
		want Action
	}{
		{"rm -rf {/etc,/usr}", ActionDeny},
		{"rm -rf /{etc,usr}", ActionDeny},
		{"rm -rf /tmp/a /{x,{y,etc}}", ActionDeny},
		{"rm {-r,-f} /etc", ActionDeny},
		{"{rm,-rf,/etc}", ActionDeny},
		{"rm -rf {/etc,/tmp/a\\,b}", ActionDeny},
		{"rm -rf {/etc,../x}", ActionDeny},
		{"rm -rf {..,/etc,/tmp/{1..3}}", ActionDeny},
		{"rm -rf {a},/etc}", ActionConfirm},
		{"{,rm} -rf /etc", ActionDeny},
		{"PRE=\n$PRE rm -rf /etc", ActionDeny},
		{`rm -rf \/etc`, ActionDeny},
		{`r\m -r\f /etc`, ActionDeny},
		{`bash -c "rm -rf \"/etc\""`, ActionDeny},
		{"rm -rf /tmp/x{1..100000}", ActionConfirm},
		{"rm -rf /tmp/x{9223372036854775806..9223372036854775807}", ActionConfirm},
		{"echo {1..1000000000}", ActionAllow},
		{"touch /tmp/f{1..100000}", ActionAllow},
		{"echo {a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}", ActionAllow},
		{`echo \{/etc,/usr\}`, ActionAllow},
		{`rm -rf "./{etc,usr}"`, ActionAllow},
		{`rm -rf ./a\ b`, ActionAllow},
	}
	start := time.Now()
	for _, tc := range cases {
		if v := g.Inspect(tc.cmd); v.Action != tc.want {
			t.Errorf("%q 本应为 %s，实际 %s\n%s", tc.cmd, tc.want, v.Action, v.Explain())
		}
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("巨大的花括号展开不该拖慢判定，用了 %s", d)
	}
	// 转义过的花括号是普通字符，不能展开。
	sc := ParseShell(`echo \{a,b\} {c,d} 'e\f' "g\"h\n"`, "/home/u")
	want := []string{"echo", "{a,b}", "c", "d", `e\f`, `g"h\n`}
	got := sc.Cmds[0].Argv
	if len(got) != len(want) {
		t.Fatalf("argv 应为 %q，实际 %q", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("argv[%d] 应为 %q，实际 %q", i, want[i], got[i])
		}
	}
}
