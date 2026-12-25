package auth

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/noir017/runabout/internal/config"
)

// 吊销单个客户端靠数据目录下的一个"投递箱"：runabout clients revoke 在 revoke.d 里放一个以
// 客户端 id 命名的空文件，服务进程看到后删掉该客户端的登记与全部令牌，再删掉这个文件。
// 命令不能直接改 oauth.json——运行中的服务随时会拿内存里的状态整体回写，改了也会被盖掉。

const revokePollInterval = time.Second

func revokeDir(dataDir string) string { return filepath.Join(dataDir, "revoke.d") }

// ApplyRevocations 处理投递箱里的吊销请求，返回处理掉的客户端 id。
// 先落盘再删请求：中途失败或崩溃，下次还会再来一遍。
func (s *Store) ApplyRevocations() ([]string, error) {
	dir := revokeDir(filepath.Dir(s.path))
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		id := e.Name()
		ids = append(ids, id)
		delete(s.data.Clients, id)
		for k, t := range s.data.Tokens {
			if t.ClientID == id {
				delete(s.data.Tokens, k)
			}
		}
		for k, r := range s.data.Refresh {
			if r.ClientID == id {
				delete(s.data.Refresh, k)
			}
		}
		for k, u := range s.data.Used {
			if u.ClientID == id {
				delete(s.data.Used, k)
			}
		}
	}
	if err := s.flush(); err != nil {
		return nil, err
	}
	for _, id := range ids {
		if err := os.Remove(filepath.Join(dir, id)); err != nil {
			return ids, err
		}
	}
	return ids, nil
}

// applyRevocations 处理吊销请求并留痕。
func (s *Server) applyRevocations() {
	ids, err := s.store.ApplyRevocations()
	for _, id := range ids {
		s.audit.Auth("client_revoked", "", id, "", "runabout clients revoke")
		s.log.Info("客户端已吊销", "client", id)
	}
	if err != nil {
		s.log.Warn("处理客户端吊销请求失败", "err", err)
	}
}

func (s *Server) watchRevocations() {
	for range time.Tick(revokePollInterval) {
		s.applyRevocations()
	}
}

// RequestRevoke 请服务吊销一个客户端。idPrefix 可以是完整 id，也可以是能唯一确定它的开头。
func RequestRevoke(dataDir, idPrefix string, users []config.User) (ClientSummary, error) {
	clients, err := ReadClients(dataDir, users)
	if err != nil {
		return ClientSummary{}, err
	}
	var hits []ClientSummary
	for _, c := range clients {
		if c.ID == idPrefix {
			hits = []ClientSummary{c}
			break
		}
		if idPrefix != "" && strings.HasPrefix(c.ID, idPrefix) {
			hits = append(hits, c)
		}
	}
	switch {
	case len(hits) == 0:
		return ClientSummary{}, fmt.Errorf("没有 id 以 %q 开头的客户端；用 runabout clients 查看", idPrefix)
	case len(hits) > 1:
		return ClientSummary{}, fmt.Errorf("有 %d 个客户端的 id 以 %q 开头，请多写几位", len(hits), idPrefix)
	}
	c := hits[0]
	if c.ID != filepath.Base(c.ID) || strings.HasPrefix(c.ID, ".") {
		return c, fmt.Errorf("客户端 id %q 不能用作文件名", c.ID)
	}
	f, err := os.OpenFile(filepath.Join(revokeDir(dataDir), c.ID), os.O_CREATE|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		return c, fmt.Errorf("%s 不存在：服务还没用支持吊销的版本启动过，先升级并启动一次", revokeDir(dataDir))
	}
	if err != nil {
		return c, err
	}
	return c, f.Close()
}

// WaitRevoked 等服务处理完吊销请求，超时返回 false。
func WaitRevoked(dataDir, id string, timeout time.Duration) bool {
	path := filepath.Join(revokeDir(dataDir), id)
	for deadline := time.Now().Add(timeout); ; time.Sleep(100 * time.Millisecond) {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}
