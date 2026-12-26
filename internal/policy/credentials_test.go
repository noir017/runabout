package policy

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/noir017/runabout/internal/config"
)

type credCase struct {
	cmd     string
	workdir string
	want    Action
}

func checkCredCases(t *testing.T, g *ShellGuard, cases []credCase) {
	t.Helper()
	for _, tc := range cases {
		v := g.InspectRequest(ShellRequest{Command: tc.cmd, Workdir: tc.workdir})
		if v.Action != tc.want {
			t.Errorf("%q（workdir=%q）本应为 %s，实际 %s\n%s", tc.cmd, tc.workdir, tc.want, v.Action, v.Explain())
		}
		if tc.want != ActionAllow && !hasRule(v, "read-credentials") {
			t.Errorf("%q 应由 read-credentials 拦下\n%s", tc.cmd, v.Explain())
		}
	}
}

// TestReadCredentialsVariants 覆盖读私钥、云凭据的各种常见写法。
func TestReadCredentialsVariants(t *testing.T) {
	checkCredCases(t, newTestGuard(t), []credCase{
		// 通配：不展开也看得出会碰到私钥
		{"cat ~/.ssh/*", "", ActionConfirm},
		{"cat ~/.ssh/id*", "", ActionConfirm},
		{"head -5 ~/.ssh/i?_rsa", "", ActionConfirm},
		{"cat ~/.s*/id_rsa", "", ActionConfirm},
		{"cat /home/*/.ssh/id_[re]*", "", ActionConfirm},
		{"P=~/.ssh/*; cat $P", "", ActionConfirm},
		{"cat ~/.??*", "", ActionConfirm},
		{"cat ~/.ssh/{config,id_rsa}", "", ActionConfirm},
		{"cat ~/.ssh/\\id_rsa", "", ActionConfirm},
		{"cat < ~/.ssh/id_*", "", ActionConfirm},
		{"sudo cat /etc/*", "", ActionConfirm},
		// 目录：递归读整个凭据目录
		{"grep -r . ~/.ssh", "", ActionConfirm},
		{"grep -rn PRIVATE ~/.ssh/", "", ActionConfirm},
		{"rg --hidden KEY ~/.ssh", "", ActionConfirm},
		{"tar czf x.tgz ~/.ssh", "", ActionConfirm},
		{"tar -cf - -C ~ .ssh", "", ActionConfirm},
		{"cp -r ~/.ssh /tmp/backup", "", ActionConfirm},
		{"cp -a ~/.aws /tmp/backup", "", ActionConfirm},
		{"rsync -a ~/.ssh/ web1:/tmp/k/", "", ActionConfirm},
		{"scp -r ~/.kube web1:/tmp/", "", ActionConfirm},
		{"zip -r k.zip ~/.ssh", "", ActionConfirm},
		{"mv ~/.ssh /tmp/s", "", ActionConfirm},
		{"ln -s ~/.ssh /tmp/s", "", ActionConfirm},
		{"find ~/.ssh -type f -exec cat {} +", "", ActionConfirm},
		{"grep -r token ~/.config/gh", "", ActionConfirm},
		// 相对路径：看工作目录，也看脚本里的 cd
		{"cat id_rsa", "/home/u/.ssh", ActionConfirm},
		{"cat id_rsa", "~/.ssh", ActionConfirm},
		{"cat ../.ssh/id_rsa", "/home/u/.ssh", ActionConfirm},
		{"cat .ssh/id_rsa", "", ActionConfirm},
		{"cat *", "/home/u/.ssh", ActionConfirm},
		{"grep -r . .", "/home/u/.ssh", ActionConfirm},
		{"rg KEY", "/home/u/.ssh", ActionConfirm},
		{"cd ~/.ssh && grep -r KEY", "", ActionConfirm},
		{"cd ~/.ssh && cat id_rsa", "", ActionConfirm},
		{"cd ~/.ssh; cat < id_rsa", "", ActionConfirm},
		{"cd && cd .ssh && cat id_rsa", "/srv/app", ActionConfirm},
		{"(cd ~/.ssh && tar cf - .)", "/srv/app", ActionConfirm},
		{"cd ~/.ssh && bash -c 'cat id_rsa'", "", ActionConfirm},
		{"cd ~/.s* && cat id_rsa", "", ActionConfirm},
		{"D=~/.ssh; cd \"$D\" && base64 id_rsa", "", ActionConfirm},
		// 不在原名单里的命令
		{"sort ~/.ssh/id_rsa", "", ActionConfirm},
		{"cut -c1-80 ~/.ssh/id_rsa", "", ActionConfirm},
		{"dd if=~/.ssh/id_rsa", "", ActionConfirm},
		{"dd if=/etc/shadow of=/tmp/s", "", ActionConfirm},
		{"vim ~/.ssh/id_rsa", "", ActionConfirm},
		{"tac ~/.netrc", "", ActionConfirm},
		{"diff ~/.ssh/id_rsa /dev/null", "", ActionConfirm},
		{"mv ~/.ssh/id_rsa /tmp/k", "", ActionConfirm},
		{"ln -s ~/.ssh/id_rsa /tmp/k", "", ActionConfirm},
		{"some-unknown-tool ~/.ssh/id_rsa", "", ActionConfirm},
		// 紧贴选项的值
		{"grep --file=/etc/shadow notes.txt", "", ActionConfirm},
		{"grep -f/etc/shadow notes.txt", "", ActionConfirm},
		{"date --file=/home/u/.ssh/id_rsa", "", ActionConfirm},
		{"date --file=id_rsa", "/home/u/.ssh", ActionConfirm},
	})
}

// TestCredentialsNotOverblocked 确认只用密钥、只看目录、只读公钥的命令不被误拦。
func TestCredentialsNotOverblocked(t *testing.T) {
	checkCredCases(t, newTestGuard(t), []credCase{
		{"cat ~/.ssh/id_ed25519.pub", "", ActionAllow},
		{"cat ~/.ssh/*.pub", "", ActionAllow},
		{"cat id_ed25519.pub", "/home/u/.ssh", ActionAllow},
		{"ssh-copy-id -i ~/.ssh/id_ed25519.pub web1", "", ActionAllow},
		{"cp ~/.ssh/id_ed25519.pub /tmp/k.pub", "", ActionAllow},
		{"git push", "/home/u/.ssh", ActionAllow},
		{"ssh -i ~/.ssh/id_x host uptime", "", ActionAllow},
		{"scp -i ~/.ssh/id_x ./a.txt host:/tmp/", "", ActionAllow},
		{"rsync -e 'ssh -i ~/.ssh/id_x' -a ./a/ host:/tmp/a/", "", ActionAllow},
		{"rsync -ave 'ssh -i ~/.ssh/id_x' ./a/ host:/tmp/a/", "", ActionAllow},
		{"rsync -a --rsh='ssh -i ~/.ssh/id_x' ./a/ host:/tmp/a/", "", ActionAllow},
		{"rsync -a --exclude=.ssh/id_rsa --exclude .netrc ./a/ /tmp/a/", "", ActionAllow},
		{"curl --cert ./c.pem --key=/home/u/.ssh/id_x https://example.com", "", ActionAllow},
		{"ls ~/.ssh", "", ActionAllow},
		{"ls -la", "/home/u/.ssh", ActionAllow},
		{"cat ~/.ssh/config", "", ActionAllow},
		{"cat config known_hosts", "/home/u/.ssh", ActionAllow},
		{"cp ./config ~/.ssh/", "", ActionAllow},
		{"rsync -a host:.ssh/config ~/.ssh/", "", ActionAllow},
		{"mv ./new_key ~/.ssh/id_new", "", ActionAllow},
		{"tar xzf keys.tgz -C ~/.ssh", "", ActionAllow},
		{"rm ~/.ssh/id_old", "", ActionAllow},
		{"sha256sum ~/.ssh/id_rsa", "", ActionAllow},
		{"find ~/.ssh -name 'id_*' -exec chmod 600 {} +", "", ActionAllow},
		{"find ~/.ssh -newer /tmp/x -ls", "", ActionAllow},
		{"kubectl --kubeconfig ~/.kube/config get pods", "", ActionAllow},
		{"some-tool --ssh-key ~/.ssh/id_rsa deploy", "", ActionAllow},
		{"some-tool --identity-file=~/.ssh/id_rsa deploy", "", ActionAllow},
		{"cat *", "/srv/app", ActionAllow},
		{"grep -rn foo *", "/home/u/project", ActionAllow},
		{"grep -rn foo .", "/home/u/project", ActionAllow},
		{"cat .env* .git*", "/home/u/project", ActionAllow},
		{"grep -rn listen /etc", "", ActionAllow},
		{"cat /etc/ssh/*_config /etc/*.conf", "", ActionAllow},
		{"cd ~/.ssh && ssh web1 'cat id_list.txt'", "", ActionAllow},
	})
}

// TestReadCredentialsLocalSymlink 确认本机执行时软链接按真实路径判定，和 read 工具一致。
func TestReadCredentialsLocalSymlink(t *testing.T) {
	g := newTestGuard(t)
	dir := t.TempDir()
	key := filepath.Join(dir, ".ssh", "id_test")
	if err := os.MkdirAll(filepath.Dir(key), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "notes.txt")
	if err := os.Symlink(key, link); err != nil {
		t.Skipf("无法创建符号链接: %v", err)
	}
	dirLink := filepath.Join(dir, "d")
	if err := os.Symlink(filepath.Dir(key), dirLink); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"cat " + link, "cat notes.txt", "cat < notes.txt", "cat d/id_test", "grep -r . d"} {
		if v := g.InspectRequest(ShellRequest{Command: cmd, Workdir: dir, Local: true}); v.Action != ActionConfirm {
			t.Errorf("本机 %q 指向私钥，本应要求确认，实际 %s", cmd, v.Action)
		}
	}
	// 远端看不到那边的软链接，本机同名文件不能拿来当依据。
	for _, req := range []ShellRequest{
		{Command: "cat notes.txt", Workdir: dir},
		{Command: "ssh web1 'cat " + link + "'", Workdir: dir, Local: true},
	} {
		if v := g.InspectRequest(req); v.Action != ActionAllow {
			t.Errorf("远端 %q 不该按本机软链接判定，实际 %s", req.Command, v.Action)
		}
	}
}

// TestDenyPathsCoverAllCommands 确认 deny_paths 对读写它的命令一律拒绝，不只是原名单里的几个；
// 只看文件名的命令照旧，说不准会做什么的命令要求确认。
func TestDenyPathsCoverAllCommands(t *testing.T) {
	cfg := config.Default()
	cfg.Policy.DenyPaths = []string{"~/.app-secrets/**", "/srv/keys/token.json"}
	g, err := NewShellGuard(cfg.Policy, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkCredCases(t, g, []credCase{
		{"cat ~/.app-secrets/a.json", "", ActionDeny},
		{"cat ~/.app-secrets/*", "", ActionDeny},
		{"cat a.json", "~/.app-secrets", ActionDeny},
		{"cd ~/.app-secrets && cat a.json", "", ActionDeny},
		{"sort ~/.app-secrets/a.json", "", ActionDeny},
		{"dd if=/srv/keys/token.json", "", ActionDeny},
		{"grep -r . ~/.app-secrets", "", ActionDeny},
		{"tar cf - ~/.app-secrets", "", ActionDeny},
		{"rm -rf ~/.app-secrets", "", ActionDeny},
		{"rm /srv/keys/token.json", "", ActionDeny},
		{"echo x | tee /srv/keys/token.json", "", ActionDeny},
		{"mv ./x /srv/keys/token.json", "", ActionDeny},
		{"cat /srv/keys/*.json", "", ActionConfirm},
		{"grep -r . /srv/keys", "", ActionConfirm},
		{"some-unknown-tool /srv/keys/token.json", "", ActionConfirm},
		{"ls -l ~/.app-secrets", "", ActionAllow},
		{"stat /srv/keys/token.json", "", ActionAllow},
		{"cat /srv/keys/readme.md", "", ActionAllow},
	})
	if v := g.InspectRequest(ShellRequest{Command: "echo x > a.json", Workdir: "~/.app-secrets"}); v.Action != ActionDeny {
		t.Errorf("在受保护目录里写相对路径应拒绝，实际 %s", v.Action)
	}
}

// scp / rsync 的 主机:路径 里，路径部分照样要比；相对路径是相对远端家目录的。
func TestCopyFromRemoteHostIsInspected(t *testing.T) {
	checkVerdicts(t, map[string]Action{
		"scp web1:.ssh/id_rsa /tmp/":            ActionConfirm,
		"scp root@web1:.aws/credentials .":      ActionConfirm,
		"scp -P 22 web1:/etc/shadow .":          ActionConfirm,
		"rsync -a web1:.ssh/ ./keys/":           ActionConfirm,
		"scp web1:/srv/app/a.txt .":             ActionAllow,
		"scp web1:.ssh/id_ed25519.pub .":        ActionAllow,
		"scp ./a.txt web1:.ssh/":                ActionAllow,
		"rsync -av web1:/srv/app/dist/ ./dist/": ActionAllow,
	})
}

// ps 的 BSD 选项 e 会带出进程的环境变量，和读 /proc/<pid>/environ 是一回事；-e、-ef 不是它。
func TestPsShowingEnvironNeedsConfirm(t *testing.T) {
	checkVerdicts(t, map[string]Action{
		"ps e":                      ActionConfirm,
		"ps auxe":                   ActionConfirm,
		"ps eww 1234":               ActionConfirm,
		"sudo ps axeww | grep app":  ActionConfirm,
		"ps -p 1 e":                 ActionConfirm,
		"ps -e":                     ActionAllow,
		"ps -ef":                    ActionAllow,
		"ps aux":                    ActionAllow,
		"ps auxww":                  ActionAllow,
		"ps axf":                    ActionAllow,
		"ps -eo pid,etime,cmd":      ActionAllow,
		"ps -u deploy":              ActionAllow,
		"ps -C node -o pid,args":    ActionAllow,
		"ps aux --sort=-rss | head": ActionAllow,
		"ps axo pid,etime,args":     ActionAllow,
		"ps o pid,comm p 1":         ActionAllow,
		"ps -o etime= -p 1234":      ActionAllow,
	})
}
