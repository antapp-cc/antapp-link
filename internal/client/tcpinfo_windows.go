//go:build windows

package client

import (
	"crypto/tls"
	"net"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// sioTCPInfo 是 SIO_TCP_INFO 的 ioctl 码。
//
// 按 Windows SDK 的 mstcpip.h：`#define SIO_TCP_INFO _WSAIORW(IOC_VENDOR,39)`。
// 注意是 _WSAIORW（IOC_INOUT）而不是 _WSAIOW：它既要传入版本号又要回读结构体，
// 用只写版本（IOC_IN）会得到 WSAEOPNOTSUPP。
// 展开：IOC_INOUT(0xC0000000) | IOC_VENDOR(0x18000000) | 39 = 0xD8000027。
const sioTCPInfo = 0xD8000027

// tcpInfoV0 对应 Windows SDK（mstcpip.h）的 TCP_INFO_v0。
//
// 字段顺序、类型和宽度必须与 SDK 完全一致：内核按这个布局写回，错一个字段后面
// 全部错位（RttUs 写成 64 位就会把 MinRttUs 一起读进来，得到一个荒谬的值）。
// Go 在 amd64 上的对齐规则与 MSVC 相同，所以不手写占位字节。
type tcpInfoV0 struct {
	State             uint32 // TCPSTATE 枚举，4 字节
	Mss               uint32
	ConnectionTimeMs  uint64
	TimestampsEnabled uint8
	RttUs             uint32 // 注意是 32 位
	MinRttUs          uint32
	BytesInFlight     uint32
	Cwnd              uint32
	SndWnd            uint32
	RcvWnd            uint32
	RcvBuf            uint32
	BytesOut          uint64
	BytesIn           uint64
	BytesReordered    uint32
	BytesRetrans      uint32
	FastRetrans       uint32
	DupAcksIn         uint32
	TimeoutEpisodes   uint32
	SynRetrans        uint8
}

// readKernelRTT 读内核维护的平滑 RTT（TCP_INFO_v0 的 RttUs）。
//
// 用它而不是自己发 PING 量：内核的 SRTT 是指数平滑值，个别包重传不会把它拉高，
// 而应用层单次往返一旦撞上 TCP 重传就要多等一个 RTO（200ms 起），面板数字会
// 跳高并保持到下一次心跳。代价是依赖 Win10 1709+ 的 SIO_TCP_INFO，老系统返回
// false，调用方回退到 PING/PONG 的中位数。
func readKernelRTT(conn net.Conn) (time.Duration, bool) {
	if tc, ok := conn.(*tls.Conn); ok {
		if nc := tc.NetConn(); nc != nil {
			conn = nc
		}
	}
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		return 0, false
	}
	raw, err := tcp.SyscallConn()
	if err != nil {
		return 0, false
	}

	var info tcpInfoV0
	version := uint32(0) // 请求 TCP_INFO_v0
	var outLen uint32
	var ioErr error
	cerr := raw.Control(func(fd uintptr) {
		ioErr = windows.WSAIoctl(
			windows.Handle(fd),
			sioTCPInfo,
			(*byte)(unsafe.Pointer(&version)), uint32(unsafe.Sizeof(version)),
			(*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)),
			&outLen, nil, 0,
		)
	})
	if cerr != nil || ioErr != nil {
		return 0, false
	}
	// RttUs 为 0 表示内核还没有采样（连接刚建立），此时不能当成 0 延迟。
	if info.RttUs == 0 {
		return 0, false
	}
	return time.Duration(info.RttUs) * time.Microsecond, true
}
