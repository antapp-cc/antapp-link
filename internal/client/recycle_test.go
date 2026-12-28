package client

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// 把周期压到毫秒级，否则一个用例要跑满整个周期。
func withFastRecycle(t *testing.T, every, probe, retry time.Duration, busy uint64, maxDeferrals ...int) {
	t.Helper()
	oldEvery, oldProbe, oldRetry, oldBusy := recycleEvery, recycleBusyProbe, recycleRetry, recycleBusyBytes
	oldMax := recycleMaxDeferrals
	md := 6
	if len(maxDeferrals) > 0 {
		md = maxDeferrals[0]
	}
	recycleEvery, recycleBusyProbe, recycleRetry, recycleBusyBytes, recycleMaxDeferrals = every, probe, retry, busy, md
	t.Cleanup(func() {
		recycleEvery, recycleBusyProbe, recycleRetry, recycleBusyBytes = oldEvery, oldProbe, oldRetry, oldBusy
		recycleMaxDeferrals = oldMax
	})
}

func TestRecycleDeferralLogsElapsedTime(t *testing.T) {
	withFastRecycle(t, 5*time.Millisecond, time.Millisecond, 5*time.Millisecond, 0)
	var logs bytes.Buffer
	s := newRecycleSession()
	s.log = slog.New(slog.NewTextHandler(&logs, nil))
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(30*time.Millisecond, cancel)
	if err := s.recycleAt(ctx); err != nil {
		t.Fatalf("canceled recycleAt returned %v", err)
	}
	if !strings.Contains(logs.String(), "deferred_for=") {
		t.Fatalf("deferral log missing elapsed duration: %s", logs.String())
	}
}

func newRecycleSession() *clientSession {
	return &clientSession{
		stats: &Stats{},
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

// 空闲到点必须返回哨兵错误，让 Run 重建会话 —— 这是「定时自动重连」的全部逻辑。
func TestRecycleAtFiresWhenIdle(t *testing.T) {
	withFastRecycle(t, 30*time.Millisecond, 10*time.Millisecond, 10*time.Millisecond, 1<<20)
	s := newRecycleSession()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	start := time.Now()
	err := s.recycleAt(ctx)
	if !errors.Is(err, errScheduledRecycle) {
		t.Fatalf("空闲到点应返回 errScheduledRecycle，实际: %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("不该拖这么久才返回，耗时 %v", d)
	}
}

// 正在传大量数据时必须推迟：重建会断 8 秒，比劣化本身更难受。
func TestRecycleAtDefersWhenBusy(t *testing.T) {
	// 门槛设得很低，只要有一点流量就算忙；推迟上限给足，确保本用例测的是「推迟到取消」
	withFastRecycle(t, 30*time.Millisecond, 10*time.Millisecond, 20*time.Millisecond, 100, 100)
	s := newRecycleSession()

	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()

	// 持续制造流量
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			default:
				s.stats.TxWritten.Add(10_000)
				time.Sleep(2 * time.Millisecond)
			}
		}
	}()
	defer func() { close(stop); wg.Wait() }()

	err := s.recycleAt(ctx)
	// 在允许推迟次数内：一直忙会推迟到 ctx 到期返回 nil，返回哨兵说明没等推迟就直接重建了
	if errors.Is(err, errScheduledRecycle) {
		t.Fatal("繁忙且在推迟上限内时不该立即重建连接")
	}
	if s.recycleDeferrals == 0 {
		t.Fatal("持续繁忙却一次推迟都没记下")
	}
}

// 繁忙不会无限推迟：到达 recycleMaxDeferrals 次后必须强制返回哨兵重建，
// 否则持续中高流量节点会被永远锁死在劣化的 ECMP 路径上。
func TestRecycleForcesRebuildAfterMaxDeferrals(t *testing.T) {
	// busy 门槛设 0：busy >= 0 恒成立，不依赖后台 goroutine 调度，每次检查必定判「忙」
	withFastRecycle(t, 5*time.Millisecond, time.Millisecond, time.Millisecond, 0, 3)
	s := newRecycleSession()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	start := time.Now()
	err := s.recycleAt(ctx)
	if !errors.Is(err, errScheduledRecycle) {
		t.Fatalf("达到最大推迟次数后应返回哨兵重建，实际: %v", err)
	}
	if s.recycleDeferrals != 3 {
		t.Fatalf("应恰好推迟 3 次后重建，实际 %d 次", s.recycleDeferrals)
	}
	if time.Since(start) > time.Second {
		t.Fatal("强制重建耗时超出预期")
	}
}

// 关闭开关（周期 <= 0）时必须立刻返回，不能阻塞。
func TestRecycleAtDisabled(t *testing.T) {
	withFastRecycle(t, 0, 10*time.Millisecond, 10*time.Millisecond, 1<<20)
	s := newRecycleSession()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	start := time.Now()
	if err := s.recycleAt(ctx); err != nil {
		t.Fatalf("关闭时不该返回错误: %v", err)
	}
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("关闭时应立刻返回，实际耗时 %v", d)
	}
}

// ctx 取消（用户手动断开）时不能返回哨兵错误，否则会被当成一次「自动重建」。
func TestRecycleAtStopsOnContextCancel(t *testing.T) {
	withFastRecycle(t, time.Hour, 10*time.Millisecond, 10*time.Millisecond, 1<<20)
	s := newRecycleSession()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()

	err := s.recycleAt(ctx)
	if errors.Is(err, errScheduledRecycle) {
		t.Fatal("ctx 取消不是到点重建")
	}
}

// 定期重建必须被翻译成「不是故障」的一句话，否则每个周期亮一个警告，
// 用户会来问「为什么老是断」。
func TestSessionEndInfoScheduledRecycle(t *testing.T) {
	lvl, reason := sessionEndInfo(errScheduledRecycle)
	if lvl != slog.LevelInfo {
		t.Fatalf("定期重建应该是 Info 级别，实际 %v", lvl)
	}
	if reason == "" {
		t.Fatal("必须给出中文原因")
	}
	if !contains(reason, "不是故障") {
		t.Fatalf("原因里要明确说明不是故障，实际: %q", reason)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}

// 非法值退回默认（默认开启）：这个开关现在是默认开、环境变量可调。
func TestEnvRecycleEvery(t *testing.T) {
	cases := []struct {
		v    string
		want time.Duration
	}{
		{"", defaultRecycleEvery},
		{"0", 0},
		{"off", 0},
		{"OFF", 0},
		{"8h", 8 * time.Hour},
		{"12h", 12 * time.Hour},
		{"30m", 30 * time.Minute},
		{"bogus", defaultRecycleEvery},
		{"-1h", defaultRecycleEvery},
	}
	for _, c := range cases {
		t.Run(c.v, func(t *testing.T) {
			t.Setenv("ANTAPP_RECYCLE", c.v)
			if got := envRecycleEvery(); got != c.want {
				t.Fatalf("ANTAPP_RECYCLE=%q 应解析成 %v，实际 %v", c.v, c.want, got)
			}
		})
	}
}

// 默认 48 小时开启：ECMP 路径劣化自检看不出来，只能靠定时换源端口。
func TestRecycleEnabledByDefault(t *testing.T) {
	if defaultRecycleEvery != 48*time.Hour {
		t.Fatalf("默认周期应为 48h，实际 %v", defaultRecycleEvery)
	}
}

// 日志里的周期显示成中文，不能是 "24h0m0s"。
func TestCNDuration(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{24 * time.Hour, "24 小时"},
		{30 * time.Minute, "30 分钟"},
		{8*time.Hour + 30*time.Minute, "8 小时 30 分钟"},
		{30 * time.Second, "30 秒"},
		{0, "0"},
	}
	for _, c := range cases {
		if got := cnDuration(c.d); got != c.want {
			t.Errorf("cnDuration(%v) = %q，want %q", c.d, got, c.want)
		}
	}
}

// 定期重建的等待必须比常规退避短：常规 Backoff 的 10 秒起步是为
// 「对端刚崩、内核还在收尾」设计的，主动断开不会撞上那种情况，
// 干等 10 秒只是白白拉低 uptime（对外部节点来说端口是关的）。
func TestRecycleDelayShorterThanBackoff(t *testing.T) {
	if recycleDelay >= Backoff(0) {
		t.Fatalf("定期重建的等待 %v 不该 >= 常规退避 %v", recycleDelay, Backoff(0))
	}
	if recycleDelay <= 0 {
		t.Fatalf("等待时间必须为正值，实际 %v", recycleDelay)
	}
	// 3 秒是实测够完成 TLS 握手 + JOIN 的量级，别退化成毫秒级导致重连必然失败
	if recycleDelay < time.Second {
		t.Fatalf("等待太短，重连会赶在 TCP 收尾前失败：%v", recycleDelay)
	}
}
