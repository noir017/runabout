package upstream

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/noir017/runabout/internal/mcp"
)

// cancelNotifyTimeout 是给上游补发取消通知的时限，和原来那次调用的 context 无关。
const cancelNotifyTimeout = 2 * time.Second

// callError 是没等到上游明确答复的失败。上游回了 JSON-RPC 结果或错误、或者用 4xx 拒绝的不算，
// 那些情况下它做没做是清楚的。
type callError struct {
	// sent 表示请求已经（可能）到了上游手里，它也许执行了。
	sent bool
	err  error
}

func (e *callError) Error() string { return e.err.Error() }
func (e *callError) Unwrap() error { return e.err }

func unsent(err error) error { return &callError{err: err} }
func sent(err error) error   { return &callError{sent: true, err: err} }

// explainCallError 把一次 tools/call 的失败写成给模型看的话：为什么没有结果，能不能放心重试。
// ctx 是调用方的 context，timedOut 表示到了这次调用自己的 timeout。
func explainCallError(ctx context.Context, err error, timeout time.Duration, timedOut bool) error {
	var ce *callError
	if !errors.As(err, &ce) {
		return err
	}
	next := "请求没有发出，可以重试"
	if ce.sent {
		next = "请求已经发出，上游可能已经执行，也可能还在执行，重试前先查结果"
	}
	if cause := mcp.StopCause(ctx); cause != nil {
		return fmt.Errorf("%w，没等到上游的结果。%s", cause, next)
	}
	if timedOut {
		return fmt.Errorf("等了 %s（timeout）没有结果。%s（%w）", timeout, next, err)
	}
	return fmt.Errorf("%w。%s", err, next)
}

// cancelReason 是取消通知里的 reason。
func cancelReason(ctx context.Context) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "timeout"
	}
	return "client cancelled"
}

func cancelParams(ctx context.Context, id int64) map[string]any {
	return map[string]any{"requestId": id, "reason": cancelReason(ctx)}
}

// undecided 报告这个状态码是否说明不了请求做没做：5xx 可能来自中间的网关，上游还在跑。
func undecided(status int) bool {
	return status >= 500 || status == http.StatusRequestTimeout
}
