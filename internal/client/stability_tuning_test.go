package client

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/antapp-cc/antapp-link/internal/proto"
)

func TestBackoffJitterStaysWithinBoundsAndVaries(t *testing.T) {
	const attempts = 1000
	seenDifferent := false
	first := BackoffJitter(2)
	for i := 0; i < attempts; i++ {
		d := BackoffJitter(3) // 基准 80s
		base := Backoff(3)
		if d < base-base/5 || d > base+base/5 {
			t.Fatalf("BackoffJitter(3)=%v 超出 ±20%% 区间 [%v, %v]", d, base-base/5, base+base/5)
		}
	}
	for i := 0; i < 50; i++ {
		if BackoffJitter(2) != first {
			seenDifferent = true
			break
		}
	}
	if !seenDifferent {
		t.Fatal("BackoffJitter 多次取值没有变化，抖动未生效")
	}
}

func TestSessionRetryDelayUsesShortDelayOnlyForExpectedErrors(t *testing.T) {
	if got := sessionRetryDelay(0, errScheduledRecycle); got != recycleDelay {
		t.Fatalf("定期重建应走短退避 %v，得到 %v", recycleDelay, got)
	}
	if got := sessionRetryDelay(3, errors.New("其它错误")); got <= recycleDelay || got < 60*time.Second {
		// BackoffJitter(3) = 80s ± 16s，应明显大于秒级短退避
		t.Fatalf("普通错误不应走短退避，得到 %v", got)
	}
	if got := sessionRetryDelay(0, errUDPChannelDead); got != recycleDelay {
		t.Fatalf("首次 UDP 中途失效应走短退避 %v，得到 %v", recycleDelay, got)
	}
	// 连续 UDP 失效（attempt 已递增）必须逐步回到常规退避，避免无限 3 秒重连风暴
	if got := sessionRetryDelay(1, errUDPChannelDead); got < 8*time.Second || got > 12*time.Second {
		t.Fatalf("第二次连续 UDP 失效应退避约 10s，实际 %v", got)
	}
	if got := sessionRetryDelay(4, errUDPChannelDead); got < 64*time.Second || got > 96*time.Second {
		t.Fatalf("attempt=4 的 UDP 失效应走 BackoffJitter(3) 即 80s±16s (64~96s)，实际 %v", got)
	}
}

func TestOverPendingBudget(t *testing.T) {
	const maxB = int64(512 << 10)
	if overPendingBudget(0, 16384, maxB) {
		t.Fatal("空队列第一批不该被字节预算拦截")
	}
	if !overPendingBudget(maxB-100, 16384, maxB) {
		t.Fatal("即将超出字节预算时应拦截")
	}
	if overPendingBudget(10<<20, 16384, 0) {
		t.Fatal("maxBytes=0 表示关闭字节预算，不应拦截")
	}
}

func TestEnqueueRespectsPendingBytesBudget(t *testing.T) {
	oldMax := slotPendingBytesMax
	t.Cleanup(func() { slotPendingBytesMax = oldMax })
	slotPendingBytesMax = 4096

	sess := newClientSession(testTunnel(t), newBlockedConn(), "sid", nil, Ack{Members: 2})
	batch := make([]byte, 1500)
	// 4096 预算、地板 1024：
	// 第 1 批入队后 1500；第 2 批后 3000（<=4096 不削峰）；
	// 第 3 批后 4500 > 4096 触发削峰：队首两批全被挤掉（1500+1500=3000 仍未降到 1024），随后第 3 批入队。
	sess.enqueue(1, batch)
	sess.enqueue(1, batch)
	sess.enqueue(1, batch)

	if got := len(sess.slotTx[1]); got != 1 {
		t.Fatalf("触顶后应挤掉旧批只保留最新批次，队列长度应为 1，实际 %d", got)
	}
	if sess.tunnel.Drops.SlotQueueFull.Load() != 2 {
		t.Fatalf("被挤掉的 2 个旧批应计入 SlotQueueFull，实际 %d", sess.tunnel.Drops.SlotQueueFull.Load())
	}
	// 未启动写协程消费，字节计数必须与队列里真实存的批次完全一致
	if got := sess.slotPendingBytes[1].Load(); got != 1500 {
		t.Fatalf("在途字节应与队列实际内容一致（1500），实际 %d", got)
	}
	_ = proto.MaxBatchBytes
}

func TestWatchUDPWrapsDeadSentinel(t *testing.T) {
	u := &udpChannel{closed: make(chan struct{})}
	cause := errors.New("模拟 UDP 通道 30 秒无回包")
	u.failErr = cause
	close(u.closed)
	s := &clientSession{udp: u}
	errCh := make(chan error, 1)
	s.watchUDP(context.Background(), errCh)

	select {
	case err := <-errCh:
		if !errors.Is(err, errUDPChannelDead) {
			t.Fatalf("watchUDP 投递的错误应包装 errUDPChannelDead，实际 %v", err)
		}
		if !strings.Contains(err.Error(), cause.Error()) {
			t.Fatalf("包装后应保留原始原因文本，实际 %v", err)
		}
	default:
		t.Fatal("watchUDP 应向 errCh 投递 UDP 失效错误")
	}
	if d := sessionRetryDelay(0, errChSentinel()); d != recycleDelay {
		t.Fatalf("首次 UDP 失效应返回短退避 %v，得到 %v", recycleDelay, d)
	}
	if d := sessionRetryDelay(4, errChSentinel()); d <= recycleDelay {
		t.Fatalf("连续 UDP 失效第 4 次不应再给短退避，得到 %v", d)
	}
}

func errChSentinel() error { return errUDPChannelDead }

func TestProbeTunnelHTTPPrefersGatewayProbeOverPublicFallback(t *testing.T) {
	var gwHits, pubHits atomic.Int32
	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gwHits.Add(1)
		if r.URL.Path != tunnelProbePath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte("Microsoft Connect Test"))
	}))
	defer gwSrv.Close()
	gwURL, _ := url.Parse(gwSrv.URL)

	// 外部兜底目标临时指向同一个测试服务器的另一个计数路径，用来验证不会被调用
	oldURLs := publicProbeURLs
	t.Cleanup(func() { publicProbeURLs = oldURLs })
	pubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		pubHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer pubSrv.Close()
	publicProbeURLs = []string{pubSrv.URL}

	// 连 80 端口不可达的网关地址时才会去公网兜底；这里直接给测试服务器的 ip:port
	if err := probeTunnelHTTP(context.Background(), gwURL.Host); err != nil {
		t.Fatalf("网关探针通时应返回 nil，实际 %v", err)
	}
	if gwHits.Load() != 1 || pubHits.Load() != 0 {
		t.Fatalf("应只打网关探针（gw=%d, pub=%d）", gwHits.Load(), pubHits.Load())
	}
}

func TestProbeTunnelHTTPFallsBackWhenGatewayReturnsNon200(t *testing.T) {
	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer gwSrv.Close()
	gwURL, _ := url.Parse(gwSrv.URL)

	pubHits := atomic.Int32{}
	pubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		pubHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer pubSrv.Close()
	oldURLs := publicProbeURLs
	t.Cleanup(func() { publicProbeURLs = oldURLs })
	publicProbeURLs = []string{pubSrv.URL}

	if err := probeTunnelHTTP(context.Background(), gwURL.Host); err != nil {
		t.Fatalf("网关探针失败但公网兜底成功时应算通过，实际 %v", err)
	}
	if pubHits.Load() != 1 {
		t.Fatalf("网关探针非 200 时应回退公网兜底，实际公网请求数 %d", pubHits.Load())
	}
}

func TestPublicProbeURLsExcludeGoogleBlackhole(t *testing.T) {
	for _, u := range publicProbeURLs {
		if strings.Contains(u, "google.com") {
			t.Fatalf("公网自检目标不应包含当前线路黑洞的 Google: %s", u)
		}
	}
	if len(publicProbeURLs) == 0 {
		t.Fatal("公网兜底目标列表不能为空")
	}
}

// 验证 udpDeadAfter 落在 (2×keepalive, 3×keepalive) 开区间内：保证 keepalive 循环
// 「先判死后发包」的顺序下，至少 2 个完整保活包丢失才会触发判死，不会丢 1 个包就误杀。
func TestUDPDeadAfterAllowsTwoFullLostKeepalives(t *testing.T) {
	if udpDeadAfter <= 2*udpKeepaliveInterval || udpDeadAfter >= 3*udpKeepaliveInterval {
		t.Fatalf("udpDeadAfter(%v) 必须严格位于 (30s, 45s)，避免在第 N 个保活发出前误判",
			udpDeadAfter)
	}
	// keepalive 在 t=15s（第 1 拍）与 t=30s（第 2 拍）判死检查时都必须处于未死状态，
	// 即 idle <= udpDeadAfter；只有到 t=45s（第 3 拍）且前两拍回包全丢才触发。
	for _, tick := range []time.Duration{udpKeepaliveInterval, 2 * udpKeepaliveInterval} {
		if tick > udpDeadAfter {
			t.Fatalf("在第 %v 拍保活发出前就被判死，会误杀单拍丢包链路", tick)
		}
	}
}

func TestGatewayProbeAddr(t *testing.T) {
	if got, ok := gatewayProbeAddr("10.10.0.1"); !ok || got != net.JoinHostPort("10.10.0.1", "80") {
		t.Fatalf("纯 IPv4 网关应默认 80 端口，得到 %q ok=%v", got, ok)
	}
	if got, ok := gatewayProbeAddr("10.10.0.1:18080"); !ok || got != "10.10.0.1:18080" {
		t.Fatalf("带端口网关应保留端口，得到 %q ok=%v", got, ok)
	}
	if _, ok := gatewayProbeAddr("not-an-ip"); ok {
		t.Fatal("非法网关不应通过校验")
	}
}

// 未达字节水位上限的微突发必须一个不丢（保留 128KiB 缓冲吸收突发的本意）。
func TestEnqueueBurstBelowBudgetDropsNothing(t *testing.T) {
	oldMax := slotPendingBytesMax
	t.Cleanup(func() { slotPendingBytesMax = oldMax })
	slotPendingBytesMax = 128 << 10

	sess := newClientSession(testTunnel(t), newBlockedConn(), "sid", nil, Ack{Members: 2})
	// 40 批 × 2KiB = 80KiB，远小于 128KiB 预算，不应丢任何一批
	for i := 0; i < 40; i++ {
		sess.enqueue(1, make([]byte, 2*1024))
	}
	if got := len(sess.slotTx[1]); got != 40 {
		t.Fatalf("预算内突发应全量入队 40 批，实际 %d", got)
	}
	if sess.tunnel.Drops.SlotQueueFull.Load() != 0 {
		t.Fatalf("预算内突发不应有丢包，实际 %d", sess.tunnel.Drops.SlotQueueFull.Load())
	}
}

// 持续超预算时：从队首挤掉最老的批次（而非直接丢新包），把队列维持在低位。
func TestEnqueueOverBudgetTrimsOldestKeepsNew(t *testing.T) {
	oldMax := slotPendingBytesMax
	t.Cleanup(func() { slotPendingBytesMax = oldMax })
	slotPendingBytesMax = 64 << 10 // 64KiB 预算

	sess := newClientSession(testTunnel(t), newBlockedConn(), "sid", nil, Ack{Members: 2})
	// 入 9 批带序号 tag 1..9 的 8KiB 批次：前 8 批恰好等于 64KiB 预算（<=不触发），第 9 批超预算触发削峰
	for i := 0; i < 9; i++ {
		b := make([]byte, 8*1024)
		b[0] = byte(i + 1)
		sess.enqueue(1, b)
	}

	if got := sess.tunnel.Drops.SlotQueueFull.Load(); got == 0 {
		t.Fatal("超预算削峰丢掉的旧批次应计入 SlotQueueFull（拥塞口径）")
	}
	if got := sess.tunnel.Drops.StaleBatch.Load(); got != 0 {
		t.Fatalf("拥塞削峰不应污染 drop_stale（会话收尾专用），实际 %d", got)
	}
	// 队列中的总字节必须 <= 预算
	if got := sess.slotPendingBytes[1].Load(); got > slotPendingBytesMax {
		t.Fatalf("削峰后在途字节 %d 超过预算 %d", got, slotPendingBytesMax)
	}

	// 把队列全部读出（不启动写协程），验证最老的 tag=1 已被挤掉、最新的 tag=9 被保留
	seen := map[byte]bool{}
	for len(sess.slotTx[1]) > 0 {
		b := <-sess.slotTx[1]
		seen[b.data[0]] = true
	}
	if seen[1] {
		t.Fatal("队首最老的 tag=1 应已被挤出丢弃")
	}
	if !seen[9] {
		t.Fatal("最新到达的 tag=9 应保留在队列里")
	}
}

// 极端情况：单批大小本身就超过字节预算（人为把环境变量调得很小），
// 挤空队列后仍放不下必须放弃本批、退出循环，不得死循环。
func TestEnqueueOversizeSingleBatchBeyondBudgetDoesNotLoop(t *testing.T) {
	oldMax := slotPendingBytesMax
	t.Cleanup(func() { slotPendingBytesMax = oldMax })
	slotPendingBytesMax = 4 * 1024

	sess := newClientSession(testTunnel(t), newBlockedConn(), "sid", nil, Ack{Members: 2})
	sess.enqueue(1, make([]byte, 16*1024))
	if len(sess.slotTx[1]) != 0 || sess.slotPendingBytes[1].Load() != 0 {
		t.Fatalf("单批超预算应放弃入队且不改变队列状态：len=%d pending=%d",
			len(sess.slotTx[1]), sess.slotPendingBytes[1].Load())
	}
}
