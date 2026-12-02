//go:build windows

package client

import (
	"testing"
	"unsafe"
)

// TestTCPInfoV0Layout 锁死结构体布局，防止以后改字段时悄悄错位。
//
// 期望值按 Windows SDK（mstcpip.h）的 TCP_INFO_v0 在 amd64 上的自然对齐算：
// ULONG 只要求 4 字节对齐，所以 TimestampsEnabled（偏移 16）之后 RttUs 落在 20，
// 而 ULONG64 的 BytesOut 要 8 对齐，落在 48。宽度写错（比如 RttUs 用 64 位）
// 会让内核把 MinRttUs 拼进来，读出荒谬的毫秒数。
func TestTCPInfoV0Layout(t *testing.T) {
	cases := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"Sizeof", unsafe.Sizeof(tcpInfoV0{}), 88},
		{"State", unsafe.Offsetof(tcpInfoV0{}.State), 0},
		{"Mss", unsafe.Offsetof(tcpInfoV0{}.Mss), 4},
		{"ConnectionTimeMs", unsafe.Offsetof(tcpInfoV0{}.ConnectionTimeMs), 8},
		{"TimestampsEnabled", unsafe.Offsetof(tcpInfoV0{}.TimestampsEnabled), 16},
		{"RttUs", unsafe.Offsetof(tcpInfoV0{}.RttUs), 20},
		{"MinRttUs", unsafe.Offsetof(tcpInfoV0{}.MinRttUs), 24},
		{"BytesInFlight", unsafe.Offsetof(tcpInfoV0{}.BytesInFlight), 28},
		{"Cwnd", unsafe.Offsetof(tcpInfoV0{}.Cwnd), 32},
		{"SndWnd", unsafe.Offsetof(tcpInfoV0{}.SndWnd), 36},
		{"RcvWnd", unsafe.Offsetof(tcpInfoV0{}.RcvWnd), 40},
		{"RcvBuf", unsafe.Offsetof(tcpInfoV0{}.RcvBuf), 44},
		{"BytesOut", unsafe.Offsetof(tcpInfoV0{}.BytesOut), 48},
		{"BytesIn", unsafe.Offsetof(tcpInfoV0{}.BytesIn), 56},
		{"BytesReordered", unsafe.Offsetof(tcpInfoV0{}.BytesReordered), 64},
		{"BytesRetrans", unsafe.Offsetof(tcpInfoV0{}.BytesRetrans), 68},
		{"FastRetrans", unsafe.Offsetof(tcpInfoV0{}.FastRetrans), 72},
		{"DupAcksIn", unsafe.Offsetof(tcpInfoV0{}.DupAcksIn), 76},
		{"TimeoutEpisodes", unsafe.Offsetof(tcpInfoV0{}.TimeoutEpisodes), 80},
		{"SynRetrans", unsafe.Offsetof(tcpInfoV0{}.SynRetrans), 84},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s = %d，期望 %d（与 SDK 布局不符）", c.name, c.got, c.want)
		}
	}
}
