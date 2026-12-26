package server

import (
	"context"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"
)

// UDP 转发端到端：外部包经转发到达「节点机」（本机 echo 代替），回包原路返回。
func TestUDPForwardEcho(t *testing.T) {
	// 节点机侧：一个 UDP echo，监听 127.0.0.1:19871
	echo, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 19871})
	if err != nil {
		t.Fatalf("echo listen: %v", err)
	}
	defer echo.Close()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := echo.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n > 0 {
				_, _ = echo.WriteToUDP(buf[:n], from)
			}
		}
	}()

	// 转发器：监听 127.0.0.1:19870，目标 127.0.0.1:19871
	f, err := newUDPForward(19870, 19871, net.ParseIP("127.0.0.1"),
		slog.New(slog.NewTextHandler(io.Discard, nil)), func() bool { return true })
	if err != nil {
		t.Fatalf("newUDPForward: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.run(ctx)
	defer f.close()
	time.Sleep(50 * time.Millisecond)

	// 外部客户端：发一个包，等回包
	client, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 19870})
	if err != nil {
		t.Fatalf("client dial: %v", err)
	}
	defer client.Close()
	payload := []byte("udp-forward-hello")
	if _, err := client.Write(payload); err != nil {
		t.Fatalf("client write: %v", err)
	}
	_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 2048)
	n, err := client.Read(buf)
	if err != nil {
		t.Fatalf("client read（转发没回来）: %v", err)
	}
	if string(buf[:n]) != string(payload) {
		t.Fatalf("回包不一致: %q", buf[:n])
	}
}

// 会话是否空闲要看「最后一次有包」而不是「最后一次 Read 开始等了多久」：
// 单向 UDP 流持续在发、目标暂时不回包时，不能每 60 秒把会话和源端口重建一次。
func TestUDPForwardKeepsActiveOneWaySession(t *testing.T) {
	target, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("目标监听: %v", err)
	}
	defer target.Close()
	go func() {
		buf := make([]byte, 64)
		for {
			if _, _, err := target.ReadFromUDP(buf); err != nil {
				return
			}
		}
	}()

	f, err := newUDPForward(0, target.LocalAddr().(*net.UDPAddr).Port, net.IPv4(127, 0, 0, 1),
		slog.New(slog.NewTextHandler(io.Discard, nil)), func() bool { return true })
	if err != nil {
		t.Fatalf("newUDPForward: %v", err)
	}
	f.idleTimeout, f.sweepEvery = 200*time.Millisecond, 30*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.run(ctx)
	defer f.close()

	client, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1),
		Port: f.listen.LocalAddr().(*net.UDPAddr).Port})
	if err != nil {
		t.Fatalf("client dial: %v", err)
	}
	defer client.Close()

	session := func() *udpForwardSession {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, s := range f.sessions {
			return s
		}
		return nil
	}

	if _, err := client.Write([]byte("hello")); err != nil {
		t.Fatalf("client write: %v", err)
	}
	var first *udpForwardSession
	deadline := time.Now().Add(time.Second)
	for first == nil && time.Now().Before(deadline) {
		first = session()
		time.Sleep(5 * time.Millisecond)
	}
	if first == nil {
		t.Fatal("首个包后应建立 UDP 转发会话")
	}

	// 每 50ms 一包，持续 600ms（3 倍空闲阈值）；目标只收不回，但会话一直活跃。
	for i := 0; i < 12; i++ {
		time.Sleep(50 * time.Millisecond)
		if _, err := client.Write([]byte("keep-sending")); err != nil {
			t.Fatalf("client write %d: %v", i, err)
		}
		if got := session(); got != first {
			t.Fatal("持续有外部流量的单向 UDP 会话被读超时误删并重建了")
		}
	}
}
