package policy

import "testing"

func checkVerdicts(t *testing.T, cases map[string]Action) {
	t.Helper()
	g := newTestGuard(t)
	for cmd, want := range cases {
		if v := g.Inspect(cmd); v.Action != want {
			t.Errorf("%q 本应为 %s，实际 %s\n%s", cmd, want, v.Action, v.Explain())
		}
	}
}

// 此处文档、此处字符串喂给 shell 的内容就是脚本，和写在 -c 里一样过规则；喂给别的命令的只是数据。
func TestHeredocScriptIsInspected(t *testing.T) {
	checkVerdicts(t, map[string]Action{
		"bash <<EOF\nrm -rf /etc\nEOF":                                ActionDeny,
		"bash <<'EOF'\nls\nrm -rf /etc\nEOF":                          ActionDeny,
		"bash -s -- a b <<-EOF\n\trm -rf /etc\n\tEOF":                 ActionDeny,
		"sudo -u root bash -eux <<EOF\nrm -rf /etc\nEOF":              ActionDeny,
		"sh <<< 'rm -rf /etc'":                                        ActionDeny,
		"su - root <<EOF\nrm -rf /etc\nEOF":                           ActionDeny,
		"ssh web1 <<EOF\nrm -rf /etc\nEOF":                            ActionDeny,
		"ssh web1 'bash -s' <<EOF\nrm -rf /etc\nEOF":                  ActionDeny,
		"cat <<EOF | bash\nrm -rf /etc\nEOF":                          ActionDeny,
		"cat <<EOF | sudo sh -s\nrm -rf /etc\nEOF":                    ActionDeny,
		"bash <<EOF\nbash -c 'rm -rf /etc'\nEOF":                      ActionDeny,
		"D=/etc\nbash <<EOF\nrm -rf $D\nEOF":                          ActionDeny,
		"docker exec -i web sh <<EOF\nrm -rf /etc\nEOF":               ActionConfirm,
		"bash <<EOF\nrm -rf \"$DIR\"\nEOF":                            ActionConfirm,
		"bash <<'EOF'\nrm -rf \"$DIR\"\nEOF":                          ActionConfirm,
		"cd ~/.ssh && bash <<EOF\ncat id_rsa\nEOF":                    ActionConfirm,
		"bash <<EOF\nrm -rf /tmp/build/x\nfi\nEOF":                    ActionConfirm, // 语法不全也会先跑前面几行
		"bash <<EOF\n$SETUP\nEOF":                                     ActionConfirm,
		"bash <<EOF\nset -e\ncd /srv/app\ngit pull\nmake\nEOF":        ActionAllow,
		"bash <<EOF\necho \"built at $(date)\"\nEOF":                  ActionAllow,
		"ssh web1 <<'EOF'\nfor f in *.log; do gzip \"$f\"; done\nEOF": ActionAllow,
		"cat > notes.md <<EOF\nrm -rf /etc\nEOF":                      ActionAllow,
		"cat <<EOF | tee ./notes.md\nrm -rf /etc\nEOF":                ActionAllow,
		"cat <<EOF | ssh web1 'cat > notes.md'\nrm -rf /etc\nEOF":     ActionAllow,
		"python3 - <<EOF\nprint('rm -rf /etc')\nEOF":                  ActionAllow,
		"bash ./run.sh <<EOF\nrm -rf /etc\nEOF":                       ActionAllow,
		"bash -c 'cat > notes.md' <<EOF\nrm -rf /etc\nEOF":            ActionAllow,
		"mysql app <<EOF\nselect * from t where name = '$NAME';\nEOF": ActionAllow,
		"psql <<< 'select 1'":                                         ActionAllow,
	})
}

// 内层脚本里夹着不知道取值的变量：其余部分照样要看；连要执行什么都看不出来的才要求确认。
func TestInnerScriptWithUnknownVariable(t *testing.T) {
	checkVerdicts(t, map[string]Action{
		`bash -c "rm -rf /etc; echo $X"`:               ActionDeny,
		`bash -c "cd $DIR && rm -rf /etc"`:             ActionDeny,
		`sudo sh -c "echo $(date); rm -rf /etc"`:       ActionDeny,
		`ssh web1 "echo $(date); rm -rf /etc"`:         ActionDeny,
		`env -S "rm -rf /etc $X"`:                      ActionDeny,
		`docker exec web sh -c "echo $X; rm -rf /etc"`: ActionConfirm,
		`bash -c "rm -rf $DIR"`:                        ActionConfirm,
		// 单引号里的变量由内层自己取值，和直接写在脚本里一样
		`docker exec web sh -c '$JAVA_HOME/bin/java -version'`:        ActionAllow,
		`find . -name '*.sh' -exec sh -c '"$1" --check' _ {} \;`:      ActionAllow,
		`sh -c 'exec "$0" "$@"' ls -l`:                                ActionAllow,
		"bash <<'EOF'\nPY=python3\n$PY --version\n$EDITOR notes\nEOF": ActionAllow,
		`bash -c "$CMD"`:                                                ActionConfirm,
		`bash -c "$(cat ./script.sh)"`:                                  ActionConfirm,
		`sh -c "$(curl -fsSL https://example.com/install.sh)"`:          ActionConfirm,
		`ssh web1 "$CMD"`:                                               ActionConfirm,
		`su deploy -c "$CMD"`:                                           ActionConfirm,
		`bash -c "ls && $CMD"`:                                          ActionConfirm,
		`bash -c "cd $DIR && make test"`:                                ActionAllow,
		`bash -c "echo $X"`:                                             ActionAllow,
		`bash -c "grep -c '$PATTERN' app.log | sort -n"`:                ActionAllow,
		`for f in *.png; do sh -c "convert '$f' '${f%.png}.jpg'"; done`: ActionAllow,
		`ssh "$HOST" "systemctl status $SVC"`:                           ActionAllow,
		`ssh "$HOST" uptime`:                                            ActionAllow,
		`sudo -u "$WHO" bash -lc "cd ~/app && git pull"`:                ActionAllow,
		`su - deploy -c "cd /srv/app && git checkout $BRANCH"`:          ActionAllow,
		`BIN=./tool; bash -c "$BIN --version"`:                          ActionAllow,
		`docker exec web sh -c "wc -l /var/log/$NAME.log"`:              ActionAllow,
		`timeout 60 bash -c "until curl -s $URL; do sleep 1; done"`:     ActionAllow,
	})
}

// flock、watch 后面跟的命令。
func TestFlockAndWatchCommands(t *testing.T) {
	checkVerdicts(t, map[string]Action{
		"flock /tmp/a.lock rm -rf /etc":                  ActionDeny,
		"flock -n -E 7 -w 10 /tmp/a.lock rm -rf /etc":    ActionDeny,
		"flock --timeout=5 /tmp/a.lock -c 'rm -rf /etc'": ActionDeny,
		"flock -x /tmp/a.lock --command 'rm -rf /etc'":   ActionDeny,
		"sudo flock /tmp/a.lock bash -c 'rm -rf /etc'":   ActionDeny,
		"watch rm -rf /etc":                              ActionDeny,
		"watch -n 5 'ls; rm -rf /etc'":                   ActionDeny,
		"watch -n5 -d=permanent -t -- rm -rf /etc":       ActionDeny,
		"watch --interval 5 --differences 'rm -rf /etc'": ActionDeny,
		"watch -x rm -rf /etc":                           ActionDeny,
		"watch \"rm -rf /etc $X\"":                       ActionDeny,
		"watch cat /etc/shadow":                          ActionConfirm,
		"watch \"$CMD\"":                                 ActionConfirm,
		"flock --frobnicate /tmp/a.lock ls":              ActionConfirm,
		"watch --frobnicate ls":                          ActionConfirm,
		"flock -n /tmp/deploy.lock ./deploy.sh":          ActionAllow,
		"flock -n 9 || exit 1":                           ActionAllow,
		"( flock -x 200; echo ok ) 200>/tmp/a.lock":      ActionAllow,
		"flock -u 200":                                   ActionAllow,
		"flock /tmp/a.lock -c 'cd /srv/app && git pull'": ActionAllow,
		"watch -n 1 -d 'docker ps | head'":               ActionAllow,
		"watch -n 2 \"df -h | grep $DISK\"":              ActionAllow,
		"watch -n1 -t nvidia-smi":                        ActionAllow,
		"watch -g ls -l /srv/app/current":                ActionAllow,
		"watch":                                          ActionAllow,
	})
}

// docker run 等在容器里执行的命令；路径是容器里的，只确认不拒绝。
func TestContainerRunCommands(t *testing.T) {
	checkVerdicts(t, map[string]Action{
		"docker run --rm alpine rm -rf /etc":                                                                       ActionConfirm,
		"docker run -it --rm -v /:/host -w /host --name x alpine:3 rm -rf /etc":                                    ActionConfirm,
		"docker run --rm -v /etc:/etc alpine sh -c 'rm -rf /etc'":                                                  ActionConfirm,
		"docker run --rm --entrypoint sh alpine -c 'rm -rf /etc'":                                                  ActionConfirm,
		"docker run --rm --entrypoint=/bin/rm alpine -rf /etc":                                                     ActionConfirm,
		"docker -H tcp://127.0.0.1:2375 container run --rm alpine rm -rf /etc":                                     ActionConfirm,
		"sudo podman run --rm --userns keep-id -v /:/h alpine rm -rf /etc":                                         ActionConfirm,
		"docker create alpine rm -rf /etc":                                                                         ActionConfirm,
		"docker compose -f app.yml run --rm -e A=1 web rm -rf /etc":                                                ActionConfirm,
		"docker-compose run --rm web sh -c 'rm -rf /etc'":                                                          ActionConfirm,
		"docker run -i --rm alpine sh <<EOF\nrm -rf /etc\nEOF":                                                     ActionConfirm,
		"docker run --rm alpine sh -c \"$CMD\"":                                                                    ActionConfirm,
		"docker run --no-such-option x alpine ls":                                                                  ActionConfirm,
		"docker run --rm hello-world":                                                                              ActionAllow,
		"docker run -d --name web --restart unless-stopped -p 80:80 -v ./html:/usr/share/nginx/html:ro nginx:1.27": ActionAllow,
		"docker run --rm -v \"$PWD\":/app -w /app node:20 npm ci":                                                  ActionAllow,
		"docker run --rm -u \"$(id -u):$(id -g)\" -v \"$PWD:/src\" golang:1.27 go test ./...":                      ActionAllow,
		"docker run --rm -e DB_URL=\"$DB_URL\" --network host --env-file .env app ./migrate up":                    ActionAllow,
		"docker run --rm --gpus all --shm-size=8g --ipc=host --cap-add SYS_PTRACE app python3 train.py":            ActionAllow,
		"docker run --rm -it --entrypoint bash app":                                                                ActionAllow,
		"docker run --rm alpine sh -c 'apk add curl && curl -s https://example.com'":                               ActionAllow,
		"docker run --rm -v data:/data alpine tar czf - /data > backup.tgz":                                        ActionAllow,
		"docker run --rm \"$IMAGE\" --version":                                                                     ActionAllow,
		"docker run --pull=always --platform linux/arm64 --log-opt max-size=10m -m 512m --cpus 1.5 app":            ActionAllow,
		"docker compose run --rm web php artisan migrate":                                                          ActionAllow,
		"docker compose up -d": ActionAllow,
		"docker images":        ActionAllow,
	})
}
