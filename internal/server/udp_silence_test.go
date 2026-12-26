package server

import (
	"context"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/antapp-cc/antapp-link/internal/proto"
)

func TestUDPSessionEndsWhenClientStopsSending(t *testing.T) {
	saved := sessionHealthCheckEvery
	sessionHealthCheckEvery = 5 * time.Millisecond
	t.Cleanup(func() { sessionHealthCheckEvery = saved })

	conn, peer := net.Pipe()
	defer peer.Close()
	sess := &session{name: "c", closed: make(chan struct{}), members: 1}
	sess.slots = []*slotConn{newSlotConn(conn)}
	sess.udp = &udpSession{owner: sess}
	sess.udp.lastClientPacket.Store(time.Now().Add(-udpClientDeadAfter - time.Second).UnixNano())

	s := &Server{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	done := make(chan struct{})
	go func() { defer close(done); s.serveSession(context.Background(), sess) }()

	select {
	case <-done:
	case <-time.After(time.Second):
		sess.close()
		t.Fatal("UDP 上行长时间没有任何认证包，会话仍没退出，下行有流量会掩盖单向失效")
	}
}

func TestUDPSessionStaysWhenClientKeepaliveArrives(t *testing.T) {
	saved := sessionHealthCheckEvery
	sessionHealthCheckEvery = 5 * time.Millisecond
	t.Cleanup(func() { sessionHealthCheckEvery = saved })

	conn, peer := net.Pipe()
	defer peer.Close()
	sess := &session{name: "c", closed: make(chan struct{}), members: 1}
	sess.slots = []*slotConn{newSlotConn(conn)}
	sess.udp = &udpSession{owner: sess}
	sess.udp.lastClientPacket.Store(time.Now().UnixNano())

	s := &Server{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	done := make(chan struct{})
	go func() { defer close(done); s.serveSession(context.Background(), sess) }()

	select {
	case <-done:
		t.Fatal("刚收到客户端 UDP 认证包的会话不应该被判超时")
	case <-time.After(60 * time.Millisecond):
	}
	sess.close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("会话关闭后 serveSession 没有退出")
	}
}

// 判活字段必须由真正通过认证的客户端 UDP 包刷新，否则新加的超时会变成固定误杀。
func TestUDPReadLoopRefreshesClientActivity(t *testing.T) {
	srv, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("监听: %v", err)
	}
	defer srv.Close()
	m := &udpMux{conn: srv, sessions: make(map[string]*udpSession),
		log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	us := newTestSess(t, "127.0.0.1", 1)
	old := time.Now().Add(-time.Minute).UnixNano()
	us.lastClientPacket.Store(old)
	m.sessions["127.0.0.1"] = us
	go m.readLoop()

	client, err := net.DialUDP("udp", nil, srv.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	us.peer.Store(client.LocalAddr().(*net.UDPAddr))
	send, err := proto.NewCipher(make([]byte, 32), 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Write(send.Seal(nil)); err != nil {
		t.Fatalf("发送认证保活: %v", err)
	}

	deadline := time.Now().Add(time.Second)
	for us.lastClientPacket.Load() == old && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if us.lastClientPacket.Load() == old {
		t.Fatal("收到通过 GCM 认证的 UDP 包后没有刷新 lastClientPacket")
	}
}
