package policy

import "testing"

// ssh 的选项能连写、能写在主机名后面，都不能把远端命令藏起来。
func TestSSHRemoteCommandIsFound(t *testing.T) {
	checkVerdicts(t, map[string]Action{
		"ssh -tp 22 web1 rm -rf /etc":                    ActionDeny,
		"ssh -E /tmp/ssh.log web1 rm -rf /etc":           ActionDeny,
		"ssh -B eth0 web1 'rm -rf /etc'":                 ActionDeny,
		"ssh -P tag -I lib.so web1 'rm -rf /etc'":        ActionDeny,
		"ssh -vvo BatchMode=yes web1 rm -rf /etc":        ActionDeny,
		"ssh web1 -t rm -rf /etc":                        ActionDeny,
		"ssh web1 -p 22 rm -rf /etc":                     ActionDeny,
		"ssh web1 -- rm -rf /etc":                        ActionDeny,
		"ssh -- web1 rm -rf /etc":                        ActionDeny,
		"ssh -tt web1 -l root sudo reboot":               ActionConfirm,
		"ssh web1 -t <<EOF\nrm -rf /etc\nEOF":            ActionDeny,
		"ssh --frob web1 rm -rf ./x":                     ActionConfirm,
		"ssh web1 rm -rf /etc":                           ActionDeny,
		"ssh web1 'cat ~/.aws/credentials'":              ActionConfirm,
		"ssh -p22 -i ~/.ssh/id_ed25519 root@web1 uptime": ActionAllow,
		"ssh -o StrictHostKeyChecking=no web1 'df -h'":   ActionAllow,
		"ssh -fNT -L 8080:127.0.0.1:80 web1":             ActionAllow,
		"ssh -J jump web1 -t 'journalctl -u app | tail'": ActionAllow,
		"ssh -V":           ActionAllow,
		"ssh web1":         ActionAllow,
		"ssh -Q cipher":    ActionAllow,
		"ssh -O exit web1": ActionAllow,
	})
}
