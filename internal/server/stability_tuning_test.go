package server

import (
	"bytes"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/antapp-cc/antapp-link/internal/pki"
	"github.com/antapp-cc/antapp-link/internal/proto"
)

// 端到端验证：客户端在服务端回 BYE 前刚发来一帧留在服务端 TCP 接收缓冲里（本会导致
// 底层 Close 发 RST 冲掉在途 BYE），writeBye 通过 CloseWrite + close_notify 仍能
// 让客户端完整读到 TypeBye 拒绝原因、随后读到干净 EOF。
func TestWriteByeDeliversReasonOverTLSThenCleanEOF(t *testing.T) {
	pkiDir := t.TempDir()
	if err := pki.Init(pkiDir); err != nil {
		t.Fatalf("pki.Init: %v", err)
	}
	srvCfg, err := pki.ServerTLSConfig(pkiDir)
	if err != nil {
		t.Fatalf("pki.ServerTLSConfig: %v", err)
	}
	inv, err := pki.Issue(pkiDir, "node-test", "127.0.0.1:62233", pki.TunnelParams{
		TunnelIP: "10.10.0.2", Gateway: "10.10.0.1", Prefix: 24, MTU: 1400,
	})
	if err != nil {
		t.Fatalf("pki.Issue: %v", err)
	}
	cliCfg, err := pki.ClientTLSConfig(inv)
	if err != nil {
		t.Fatalf("client tls cfg: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	done := make(chan error, 1)
	go func() {
		raw, err := ln.Accept()
		if err != nil {
			done <- err
			return
		}
		defer raw.Close()
		tlsSrv := tls.Server(raw, srvCfg)
		_ = tlsSrv.SetDeadline(time.Now().Add(5 * time.Second))
		if err := tlsSrv.Handshake(); err != nil {
			done <- err
			return
		}
		// 把读超时先放开，不等客户端那帧，直接拒绝并 CloseWrite，让接收缓冲留数据
		_ = tlsSrv.SetDeadline(time.Time{})
		_ = tlsSrv.SetWriteDeadline(time.Now().Add(3 * time.Second))
		_ = proto.WriteFrame(tlsSrv, proto.TypeBye, []byte("槽位不可用"))
		_ = tlsSrv.CloseWrite()
		// 故意停顿 150ms，等客户端把残留在接收缓冲里的 Hello 发完再 Close
		time.Sleep(150 * time.Millisecond)
		done <- nil
	}()

	rawCli, err := net.DialTimeout("tcp", ln.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer rawCli.Close()
	tlsCli := tls.Client(rawCli, cliCfg)
	_ = tlsCli.SetDeadline(time.Now().Add(5 * time.Second))
	if err := tlsCli.Handshake(); err != nil {
		t.Fatalf("客户端 TLS 握手失败: %v", err)
	}
	// 先发一帧让服务端接收缓冲有未读数据，随后再读 BYE
	_ = proto.WriteFrame(tlsCli, proto.TypeHello, []byte(`{"version":1}`))

	typ, payload, err := proto.ReadFrame(tlsCli)
	if err != nil {
		t.Fatalf("应在关闭前读到 TypeBye，实际报错: %v", err)
	}
	if typ != proto.TypeBye || !bytes.Equal(payload, []byte("槽位不可用")) {
		t.Fatalf("BYE 内容不符: typ=%v payload=%s", typ, string(payload))
	}
	_ = tlsCli.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := proto.ReadFrame(tlsCli); err != io.EOF {
		t.Fatalf("close_notify 后预期 EOF，实际 %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("服务端协程报错: %v", err)
	}
}

func newBareSlotConn() *slotConn {
	sc := &slotConn{
		out:    make(chan []byte, slotQueueLen),
		closed: make(chan struct{}),
	}
	sc.touch()
	return sc
}

func TestTunnelSessionUsableChecksIdleAndClosed(t *testing.T) {
	now := time.Now()
	sess := &session{closed: make(chan struct{}), slots: []*slotConn{newBareSlotConn()}}
	sess.slots[0].touch()
	if !tunnelSessionUsable(sess, now) {
		t.Fatal("刚收到过控制帧的活跃会话应可用于转发")
	}
	sess.slots[0].lastSeen.Store(now.Add(-(tunnelForwardIdleLimit + time.Second)).UnixNano())
	if tunnelSessionUsable(sess, now) {
		t.Fatal("控制连接静默超过阈值时不应继续向隧道拨号")
	}
	close(sess.closed)
	if tunnelSessionUsable(sess, now) {
		t.Fatal("已收尾的会话不可用")
	}
	if tunnelSessionUsable(nil, now) {
		t.Fatal("nil 会话不可用")
	}
	emptySess := &session{closed: make(chan struct{})}
	if tunnelSessionUsable(emptySess, now) {
		t.Fatal("slots 为空的会话不可用且不能 panic")
	}
}

func TestSlotQueueBytesBudgetDropsBeforeAllocating(t *testing.T) {
	oldMax := slotQueueBytesMax
	t.Cleanup(func() { slotQueueBytesMax = oldMax })
	slotQueueBytesMax = 3000

	sc := newBareSlotConn()
	// 不启动 writeLoop，手动放入第一批 1500 字节（让 pendingBytes 与 out 同步）
	sc.out <- make([]byte, 1500)
	sc.pendingBytes.Add(1500)

	// 1500+2000=3500 > 3000，字节水位拦截
	sc.enqueue(make([]byte, 2000))
	if got := len(sc.out); got != 1 {
		t.Fatalf("超字节水位应丢弃新批，out 长度应为 1，实际 %d", got)
	}
	if sc.drops.Load() != 1 {
		t.Fatalf("超字节水位丢弃应计入 drops，实际 %d", sc.drops.Load())
	}
	// 1500+1200=2700 <= 3000，放行
	sc.enqueue(make([]byte, 1200))
	if got := len(sc.out); got != 2 {
		t.Fatalf("未超字节水位应放行，out 长度应为 2，实际 %d", got)
	}
}

func TestShouldLogUDPForwardFullRateLimited(t *testing.T) {
	udpForwardCounters.lastFullLogUnixNano.Store(0)
	t0 := time.Now().UnixNano()
	if !shouldLogUDPForwardFull(t0) {
		t.Fatal("第一次满表事件应打印告警")
	}
	if shouldLogUDPForwardFull(t0 + int64(10*time.Second)) {
		t.Fatal("60 秒窗口内重复满表事件不应重复刷屏")
	}
	if !shouldLogUDPForwardFull(t0 + int64(61*time.Second)) {
		t.Fatal("超过 60 秒窗口后应允许再次告警")
	}
}

func TestUDPForwardSessionAccountingAndRefusal(t *testing.T) {
	// 用不可路由的目标端口与受控上限验证 active/refused 计数增减
	f, err := newUDPForward(0, 9, net.ParseIP("127.0.0.1"), nil, func() bool { return true })
	if err != nil {
		t.Fatalf("newUDPForward: %v", err)
	}
	// 关闭它默认监听的临时端口，用自由端口避免冲突（或直接不启动 run，只调 dispatch）
	defer f.close()
	// 把 listen 换成未关闭的 dummy UDP socket 以便 WriteToUDP 回包路径可测（dispatch 本身只写 sess.conn）
	ln, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	_ = f.listen.Close()
	f.listen = ln
	defer ln.Close()

	beforeActive := udpForwardCounters.activeSessions.Load()
	beforeRefused := udpForwardCounters.refusedSessions.Load()
	// 把该实例的 maxSessions 用包级 var 临时压成 2 测上限
	oldMax := udpForwardMaxSessions
	t.Cleanup(func() { udpForwardMaxSessions = oldMax })
	udpForwardMaxSessions = 2

	f.idleTimeout = 30 * time.Second
	f.dispatch(&net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 40001}, []byte("a"))
	f.dispatch(&net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 40002}, []byte("b"))
	f.dispatch(&net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 40003}, []byte("c"))

	if got := int(udpForwardCounters.activeSessions.Load() - beforeActive); got != 2 {
		t.Fatalf("应只有 2 个活跃会话，实际 %d", got)
	}
	if got := udpForwardCounters.refusedSessions.Load() - beforeRefused; got != 1 {
		t.Fatalf("超上限的 1 个来源应计入拒建，实际 %d", got)
	}

	// 回收会话后活跃计数必须回落（先取出再逐条调 removeSession，避免持锁重入自锁）
	f.mu.Lock()
	keys := make([]string, 0, len(f.sessions))
	sessions := make([]*udpForwardSession, 0, len(f.sessions))
	for k, s := range f.sessions {
		keys = append(keys, k)
		sessions = append(sessions, s)
	}
	f.mu.Unlock()
	for i := range keys {
		f.removeSession(keys[i], sessions[i])
	}
	if got := udpForwardCounters.activeSessions.Load() - beforeActive; got != 0 {
		t.Fatalf("会话全部移除后活跃计数应归零增量，实际差值 %d", got)
	}
}

func TestNCSIProbeHandlerServesExpectedProbeBody(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, ncsiProbePath, nil)
	rec := httptest.NewRecorder()
	ncsiProbeHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(ncsiProbeBody)) {
		t.Fatalf("NCSI 探针应答不符: code=%d body=%q", rec.Code, rec.Body.String())
	}
}
