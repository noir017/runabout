package policy

import "testing"

// 前一段写死的输出就是后一段的标准输入：喂给 shell 是脚本，喂给 xargs 是参数。
func TestLiteralPipeInputIsInspected(t *testing.T) {
	checkVerdicts(t, map[string]Action{
		`echo 'rm -rf /etc' | bash`:                    ActionDeny,
		`echo "rm -rf /etc" | sudo sh`:                 ActionDeny,
		`echo -e 'ls\nreboot' | sh -s`:                 ActionConfirm,
		`printf 'cd /tmp\nrm -rf %s\n' /etc | bash`:    ActionDeny,
		`printf '%s\n' 'cat /etc/shadow' | bash`:       ActionConfirm,
		`echo reboot | ssh web1`:                       ActionConfirm,
		`echo 'rm -rf /etc' | ssh web1 bash`:           ActionDeny,
		`true | echo 'rm -rf /etc' | bash`:             ActionDeny,
		`echo 'rm -rf /etc' | tee a.sh | bash`:         ActionDeny,
		`printf 'rm -rf /etc\n' a b | bash`:            ActionDeny,
		`printf 'rm -rf /etc %s' | bash`:               ActionDeny,
		`printf '%s%s ' rm ' -rf /etc' | bash`:         ActionDeny,
		`echo "$CMD" | bash`:                           ActionConfirm,
		`echo 'cd /srv/app && git pull' | ssh web1 sh`: ActionAllow,
		`echo 'rm -rf /etc' | tee notes.md`:            ActionAllow,
		`echo 'rm -rf /etc' | grep rm`:                 ActionAllow,
		`echo "select 1" | psql app`:                   ActionAllow,
		`echo y | ./install.sh`:                        ActionAllow,
		`echo 'rm -rf /etc' | bash ./filter.sh`:        ActionAllow,

		`echo /etc | xargs rm -rf`:                      ActionDeny,
		`echo /tmp/x /etc | xargs -n 1 rm -rf`:          ActionDeny,
		`echo /etc | xargs -I{} rm -rf {}`:              ActionDeny,
		`echo etc | xargs -I % sudo rm -rf /%`:          ActionDeny,
		`echo /etc | xargs --replace rm -rf {}/`:        ActionDeny,
		`printf '/etc\0/usr\0' | xargs -0 rm -rf`:       ActionDeny,
		`xargs rm -rf <<< /etc`:                         ActionDeny,
		"xargs rm -rf <<EOF\n/tmp/a\n/etc\nEOF":         ActionDeny,
		`echo 'rm -rf /etc' | xargs -I{} sh -c '{}'`:    ActionDeny,
		`echo ~/.ssh/id_rsa | xargs cat`:                ActionConfirm,
		`echo "$DIR" | xargs rm -rf`:                    ActionConfirm,
		`echo web1 web2 | xargs -n1 -I{} ssh {} uptime`: ActionAllow,
		`echo ./build ./dist | xargs rm -rf`:            ActionAllow,
		`echo a b c | xargs -n1 echo`:                   ActionAllow,

		`find /etc -type f | xargs rm -f`:                         ActionConfirm,
		`find / -name core | xargs sudo rm -f`:                    ActionConfirm,
		`find . -type f -print0 | xargs -0 rm`:                    ActionConfirm,
		`find / -type f | grep '\.conf$' | xargs rm`:              ActionConfirm,
		`find ~/.ssh -type f | xargs cat`:                         ActionConfirm,
		`find ~/.ssh -type f | sort | xargs -I{} cat {}`:          ActionConfirm,
		`find . -name '*.o' -print0 | xargs -0 rm -f`:             ActionAllow,
		`find . -name __pycache__ -type d | xargs rm -rf`:         ActionAllow,
		`find . -type f | grep -v keep | xargs rm -f`:             ActionAllow,
		`find ./logs -mtime +7 | sort | xargs -r rm -f`:           ActionAllow,
		`find . -type f | xargs grep -l TODO`:                     ActionAllow,
		`find /etc -name '*.conf' | xargs grep -n listen`:         ActionAllow,
		`find . -name '*.go' | xargs -P4 -n10 gofmt -l`:           ActionAllow,
		`git ls-files '*.sh' | xargs shellcheck`:                  ActionAllow,
		`ls -t ./backups | tail -n +6 | xargs -I{} rm backups/{}`: ActionAllow,
	})
}
