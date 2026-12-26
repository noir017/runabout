package policy

import "testing"

// 停的是同一个服务、杀的是同一个进程，写法不同结论也要一样。
func TestServiceAndProcessNamedDifferently(t *testing.T) {
	checkVerdicts(t, map[string]Action{
		"systemctl stop sshd.service":                 ActionConfirm,
		"systemctl --now disable ssh.socket":          ActionConfirm,
		"systemctl restart nginx.service":             ActionConfirm,
		"systemctl stop docker.service docker.socket": ActionConfirm,
		"systemctl restart app.service":               ActionAllow,
		"systemctl status sshd.service":               ActionAllow,
		"pkill -f '[r]unabout'":                       ActionConfirm,
		"pkill ssh":                                   ActionConfirm, // pkill 按正则匹配，sshd 也中
		"pkill '^sshd$'":                              ActionConfirm,
		"pkill -f 'node server.js'":                   ActionAllow,
		"pkill -x nginx":                              ActionAllow,
		"killall ssh":                                 ActionAllow, // killall 要全名相同
		"pkill -f '('":                                ActionAllow,
	})
}
