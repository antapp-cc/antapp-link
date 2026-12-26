package client

import (
	"context"
	"testing"
)

// 切网提交时可能正卡在 dial / TLS / HELLO_ACK / UDP probe：ReconnectNow 必须取消
// 当前 attempt，而不是只对已经建立的会话 closeAll。
func TestReconnectNowCancelsInFlightAttempt(t *testing.T) {
	tun := testTunnel(t)
	attemptCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tun.attemptMu.Lock()
	tun.attemptCancel = cancel
	tun.attemptMu.Unlock()

	tun.ReconnectNow()
	select {
	case <-attemptCtx.Done():
	default:
		t.Fatal("ReconnectNow 没有取消在途的建连 attempt")
	}
	select {
	case <-tun.wake:
		t.Fatal("取消在途 attempt 不应再留 wake 令牌，否则会污染下一次退避")
	default:
	}
	if tun.reconnectSeq.Load() == 0 {
		t.Fatal("ReconnectNow 应推进迁移序号，让 Run 把主动取消与普通断线区分开")
	}
}

// 没有在途 attempt 时（退避等待中）才需要用 wake 把 Run 叫醒。
func TestReconnectNowWakesBackoffWithoutAttempt(t *testing.T) {
	tun := testTunnel(t)
	tun.ReconnectNow()
	select {
	case <-tun.wake:
	default:
		t.Fatal("退避等待中没有 attempt 可取消，应留下 wake 令牌")
	}
}

// 普通 Kick 只唤醒退避，不能打断在途 attempt。
func TestKickDoesNotCancelAttempt(t *testing.T) {
	tun := testTunnel(t)
	attemptCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tun.attemptMu.Lock()
	tun.attemptCancel = cancel
	tun.attemptMu.Unlock()

	tun.Kick()
	select {
	case <-attemptCtx.Done():
		t.Fatal("普通 Kick 不应取消在途 attempt")
	default:
	}
	select {
	case <-tun.wake:
	default:
		t.Fatal("Kick 应留下唤醒令牌")
	}
}
