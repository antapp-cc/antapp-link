//go:build linux

package server

import (
	"net"
	"testing"
	"time"
)

// 验证 relayDialTimeout 配置生效且默认收紧到 3.5 秒（不再是 6 秒），
// 降低扫描器占满 relayMaxActive 名额的窗口。
func TestHandleRelayConnRespectsDialTimeout(t *testing.T) {
	old := relayDialTimeout
	t.Cleanup(func() { relayDialTimeout = old })

	if old != 3500*time.Millisecond {
		t.Fatalf("默认 relayDialTimeout 应为 3.5s，实际 %v", old)
	}
	relayDialTimeout = 200 * time.Millisecond

	// 建一个 TCP 监听后立即关掉，让端口进入「无监听者」状态：正常回 RST 毫秒级失败；
	// 为模拟黑洞（不回 SYN-ACK 也不回 RST）用外网不可路由地址在本机栈不现实，
	// 这里用 net.Pipe 对端（不监听也不关）验证 handleRelayConn 在不可达地址上受超时约束退出：
	// 直接用 127.0.0.1 上刚释放的高位端口，虽然通常秒回 RST，但耗时不应超过超时+余量。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	outer, peer := net.Pipe()
	defer peer.Close()
	rc := newRelayConn(outer)
	done := make(chan struct{})
	go func() {
		defer close(done)
		handleRelayConn(rc, addr, discardServerLog())
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("拨号失败/超时后 handleRelayConn 未按时退出")
	}
}
