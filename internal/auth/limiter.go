package auth

import (
	"net/netip"
	"sync"
	"time"

	"github.com/noir017/runabout/internal/idgen"
)

// 前几次输错不用等；之后每错一次等待翻倍，从 1 秒到 5 分钟封顶。隔一小时没再试就重新计数。
const (
	loginFreeTries = 5
	loginMaxWait   = 5 * time.Minute
	loginForget    = time.Hour
	loginMaxKeys   = 10_000
)

// loginLimiter 给连续失败的登录加递增等待。只在内存里，重启清零。
type loginLimiter struct {
	mu    sync.Mutex
	fails map[string]*loginFails
}

type loginFails struct {
	n     int
	until time.Time // 在此之前不受理
}

// loginKey 按用户名加来源计数：只按用户名的话，谁都能把真用户锁在外面。
// IPv6 按 /64 算，一个用户手里通常就有整段。
func loginKey(username, ip string) string {
	if a, err := netip.ParseAddr(ip); err == nil && a.Is6() && !a.Is4In6() {
		if p, err := a.Prefix(64); err == nil {
			ip = p.String()
		}
	}
	return idgen.Hash(username + "\x00" + ip)
}

// begin 在验密码之前调用：返回 0 表示可以验，否则是还要等多久。
// 放行时先按失败记一次，成功了再由 succeed 清掉，这样并发猜测也绕不过计数。
func (l *loginLimiter) begin(key string, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.fails[key]
	if f != nil && now.After(f.until.Add(loginForget)) {
		f = nil
	}
	if f == nil {
		if l.fails == nil {
			l.fails = map[string]*loginFails{}
		}
		for k := range l.fails { // 记录数有上限，满了随便丢一个
			if len(l.fails) < loginMaxKeys {
				break
			}
			delete(l.fails, k)
		}
		f = &loginFails{until: now}
		l.fails[key] = f
	}
	if wait := f.until.Sub(now); wait > 0 {
		return wait
	}
	f.n++
	f.until = now
	if over := f.n - loginFreeTries; over >= 0 {
		wait := loginMaxWait
		if over < 9 { // 2^9 秒已超过上限，再移位没有意义
			wait = min(wait, time.Second<<over)
		}
		f.until = now.Add(wait)
	}
	return 0
}

func (l *loginLimiter) succeed(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.fails, key)
}
