package client

import (
	"errors"
	"testing"
	"time"
)

// 握手成功不代表连接可用：同配置两端的会话互相取代时，被踢的一方也会先完成
// HELLO_ACK。只有稳定存活过一段时间才清零退避，否则会固定每 10 秒互踢一次。
func TestBackoffOnlyResetsAfterStableSession(t *testing.T) {
	if sessionResetsBackoff(true, time.Second) {
		t.Fatal("刚握手就被踢掉的短命会话不该清零退避")
	}
	if !sessionResetsBackoff(true, sessionStableAfter) {
		t.Fatal("稳定存活够久的会话应清零退避，避免偶发断线后一直等几分钟")
	}
	if sessionResetsBackoff(false, time.Hour) {
		t.Fatal("从未连上的会话不该清零退避")
	}
}

// 定期重建是主动行为，不该让下一次失败从更大的退避档位起步。
func TestScheduledRecycleDoesNotBumpBackoffAttempt(t *testing.T) {
	if got := nextBackoffAttempt(3, errScheduledRecycle); got != 3 {
		t.Fatalf("定期重建后 attempt=%d，期望保持 3", got)
	}
	if got := nextBackoffAttempt(3, errors.New("普通断线")); got != 4 {
		t.Fatalf("普通断线后 attempt=%d，期望 4", got)
	}
	if got := nextBackoffAttempt(10, errors.New("普通断线")); got != 10 {
		t.Fatalf("attempt 应封顶 10，实际 %d", got)
	}
}
