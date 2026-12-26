package policy

import "testing"

// 要删、要写的到底是哪里：换种写法指到同一个地方，结论要一样。
func TestDestructiveTargetWrittenDifferently(t *testing.T) {
	checkVerdicts(t, map[string]Action{
		// 目标来自命令替换，和 rm -rf "$DIR" 一样说不准
		`rm -rf $(cat list)`:        ActionConfirm,
		`rm -rf "$(cat dir)"/`:      ActionDeny, // 命令没有输出时就是 rm -rf /
		"rm -rf `cat list`":         ActionConfirm,
		`rm -f $(git ls-files -d)`:  ActionAllow,
		`chown -R app $(cat dir)`:   ActionConfirm,
		`chmod 644 $(git ls-files)`: ActionAllow,
		// 命令名看不出来，但看得出是在递归删系统目录
		`$(which rm) -rf /etc`: ActionConfirm,
		`"$RM" -rf /etc`:       ActionConfirm,
		`$TOOL -rf ./build`:    ActionAllow,
		`$EDITOR notes.md`:     ActionAllow,
		// 别人的家目录、~+（当前目录）
		`rm -rf ~bob`:           ActionConfirm,
		`rm -rf ~bob/`:          ActionConfirm,
		`rm -rf ~+`:             ActionConfirm,
		`rm -rf ~bob/tmp/cache`: ActionAllow,
		`rm -rf ./~cache`:       ActionAllow,
		// 长选项可以缩写
		`rm --recurs --force /etc`:         ActionDeny,
		`chmod --recurs 777 /etc`:          ActionDeny,
		`iptables --flu`:                   ActionConfirm,
		`rm --force ./a.txt`:               ActionAllow,
		`chmod --reference=a /srv/app/b/c`: ActionAllow,
		// 先 cd 过去再用相对路径
		`cd / && rm -rf etc`:                            ActionConfirm,
		`cd / && rm -rf ./usr var/`:                     ActionConfirm,
		`cd /etc/nginx && rm -rf ..`:                    ActionConfirm,
		`cd /usr && rm -rf ../etc`:                      ActionConfirm,
		`cd / && chmod -R 777 etc`:                      ActionConfirm,
		`cd / && mv etc etc.bak`:                        ActionConfirm,
		`cd / && find . -name '*.conf' -delete`:         ActionConfirm,
		`cd /etc && rm passwd`:                          ActionConfirm,
		`cd /etc && echo x > passwd`:                    ActionConfirm,
		`cd /etc && echo x | tee -a sudoers`:            ActionConfirm,
		`cd /var/www/app && rm -rf node_modules`:        ActionAllow,
		`cd /srv/app && rm -rf dist && make`:            ActionAllow,
		`cd /etc/nginx && cp nginx.conf nginx.conf.bak`: ActionAllow,
		`cd /tmp/x && rm -rf etc usr`:                   ActionAllow,
		`cd ~/app && rm -rf build`:                      ActionAllow,
		// 重定向的几种写法
		`echo x &> /dev/sda`:            ActionDeny,
		`echo x &>> /dev/sda`:           ActionDeny,
		`echo x 1<> /dev/sda`:           ActionDeny,
		`echo x 1<> /etc/passwd`:        ActionConfirm,
		`echo x &> /etc/passwd`:         ActionConfirm,
		`: >| /var/log/syslog`:          ActionConfirm,
		`truncate -s 0 /etc/passwd`:     ActionConfirm,
		`make &> build.log`:             ActionAllow,
		`make &>> /var/log/build.log`:   ActionAllow,
		`exec 3<>/dev/tcp/127.0.0.1/80`: ActionAllow,
		// dd 写到哪里看不出来
		`dd if=a.img of="$DISK"`:                  ActionConfirm,
		`dd if=a.img of=$(cat dev) bs=4M`:         ActionConfirm,
		`dd if=/dev/zero of=./swap bs=1M count=1`: ActionAllow,
		`dd if=/dev/zero of="$DIR/swap" count=1`:  ActionAllow,
	})
}

// 工作目录是参数传进来的时候也一样。
func TestRelativeTargetInWorkdir(t *testing.T) {
	g := newTestGuard(t)
	for _, tc := range []struct {
		dir, cmd string
		want     Action
	}{
		{"/", "rm -rf etc", ActionConfirm},
		{"/etc", "rm passwd", ActionConfirm},
		{"/etc", "rm -rf *", ActionConfirm},
		{"/", "chown -R app usr", ActionConfirm},
		{"/srv/app", "rm -rf etc", ActionAllow},
		{"/root", "rm -rf build", ActionAllow},
		{"/srv", "rm -rf app/dist", ActionAllow},
	} {
		if v := g.InspectRequest(ShellRequest{Command: tc.cmd, Workdir: tc.dir}); v.Action != tc.want {
			t.Errorf("在 %s 里 %q 本应为 %s，实际 %s\n%s", tc.dir, tc.cmd, tc.want, v.Action, v.Explain())
		}
	}
}
