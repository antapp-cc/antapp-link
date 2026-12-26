//go:build linux

package server

import (
	"io"
	"log/slog"
	"net"
	"testing"
	"time"
)

func discardServerLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// 清扫/停机关闭 relayConn 时必须连 upstream 一起关。只关外层的话，对端不写也不关，
// 反向 io.Copy 会一直阻塞在 upstream.Read，fd、两个协程和 active 名额都永久漏掉。
func TestRelayCloseUnblocksSilentUpstream(t *testing.T) {
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("目标监听: %v", err)
	}
	defer target.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := target.Accept()
		if err == nil {
			accepted <- conn
		}
	}()

	outerLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("外层监听: %v", err)
	}
	defer outerLn.Close()
	externalCh := make(chan net.Conn, 1)
	go func() {
		conn, err := net.Dial("tcp", outerLn.Addr().String())
		if err == nil {
			externalCh <- conn
		}
	}()
	outer, err := outerLn.Accept()
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	defer outer.Close()
	external := <-externalCh
	defer external.Close()

	rc := newRelayConn(outer)
	done := make(chan struct{})
	go func() {
		defer close(done)
		handleRelayConn(rc, target.Addr().String(), discardServerLog())
	}()

	var upstream net.Conn
	select {
	case upstream = <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("relay 没有拨号到目标")
	}
	// 目标只持有连接，不读不写也不关。
	time.Sleep(50 * time.Millisecond)
	_ = rc.Close() // 模拟 sweep/stop
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		_ = upstream.Close()
		_ = external.Close()
		<-done
		t.Fatal("关闭 relayConn 后 handleRelayConn 仍卡在静默 upstream 的 Read 上（会话泄漏）")
	}
	_ = upstream.Close()
}

// 完整关闭要连 upstream 一起收掉，但正常的半关闭必须仍然只关写方向：
// 外部客户端发完请求后 CloseWrite，目标稍后返回的应答不能被截断。
func TestRelayHalfCloseStillDeliversReply(t *testing.T) {
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("目标监听: %v", err)
	}
	defer target.Close()
	go func() {
		conn, err := target.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.ReadAll(conn) // 等外部 CloseWrite 后的 EOF
		_, _ = conn.Write([]byte("late reply"))
	}()

	outerLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("外层监听: %v", err)
	}
	defer outerLn.Close()
	externalCh := make(chan net.Conn, 1)
	go func() {
		conn, err := net.Dial("tcp", outerLn.Addr().String())
		if err == nil {
			externalCh <- conn
		}
	}()
	outer, err := outerLn.Accept()
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	defer outer.Close()
	external := <-externalCh
	defer external.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		handleRelayConn(newRelayConn(outer), target.Addr().String(), discardServerLog())
	}()
	if _, err := external.Write([]byte("request")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := external.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	_ = external.SetReadDeadline(time.Now().Add(2 * time.Second))
	reply, err := io.ReadAll(external)
	if err != nil {
		t.Fatalf("read reply: %v", err)
	}
	if string(reply) != "late reply" {
		t.Fatalf("半关闭后应答被截断：读到的 %q", reply)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("双向复制结束后 handleRelayConn 没有退出")
	}
}
