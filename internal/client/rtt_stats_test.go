package client

import (
	"testing"
	"time"
)

func TestStatsRTTMedianIgnoresOutlier(t *testing.T) {
	var s Stats
	if got := s.RTT(); got != 0 {
		t.Fatalf("没有样本时应返回 0，实际 %v", got)
	}

	// 四次正常往返，一次被 TCP 重传污染（多出一个 RTO）。
	for _, d := range []time.Duration{
		60 * time.Millisecond,
		62 * time.Millisecond,
		260 * time.Millisecond, // 重传
		58 * time.Millisecond,
		61 * time.Millisecond,
	} {
		s.observeRTT(d)
	}
	if got := s.RTT(); got != 61*time.Millisecond {
		t.Errorf("中位数应为 61ms（异常样本不改变结论），实际 %v", got)
	}
	if last := time.Duration(s.RTTNanos.Load()); last != 61*time.Millisecond {
		t.Errorf("RTTNanos 应保留最后一次样本，实际 %v", last)
	}

	// 链路真的变慢时中位数必须跟着涨，不能被历史样本拖住。
	for i := 0; i < rttSamples; i++ {
		s.observeRTT(300 * time.Millisecond)
	}
	if got := s.RTT(); got != 300*time.Millisecond {
		t.Errorf("持续变慢后中位数应为 300ms，实际 %v", got)
	}
}

func TestStatsRTTFewerSamplesThanWindow(t *testing.T) {
	var s Stats
	s.observeRTT(80 * time.Millisecond)
	s.observeRTT(40 * time.Millisecond)
	s.observeRTT(60 * time.Millisecond)
	// 三个样本排序后是 40/60/80，中位数 60。
	if got := s.RTT(); got != 60*time.Millisecond {
		t.Errorf("三个样本的中位数应为 60ms，实际 %v", got)
	}
}
