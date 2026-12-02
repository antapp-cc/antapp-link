//go:build windows

package client

import (
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// diagKernelRTT 和 readKernelRTT 走同一条 ioctl，但把结构体和错误原样交回来，
// 供测试区分「调用失败」和「内核还没采样」。
func diagKernelRTT(conn net.Conn) (tcpInfoV0, error) {
	var info tcpInfoV0
	if tc, ok := conn.(*tls.Conn); ok {
		if nc := tc.NetConn(); nc != nil {
			conn = nc
		}
	}
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		return info, fmt.Errorf("不是 *net.TCPConn，而是 %T", conn)
	}
	raw, err := tcp.SyscallConn()
	if err != nil {
		return info, err
	}
	version := uint32(0)
	var outLen uint32
	var ioErr error
	cerr := raw.Control(func(fd uintptr) {
		ioErr = windows.WSAIoctl(
			windows.Handle(fd), sioTCPInfo,
			(*byte)(unsafe.Pointer(&version)), uint32(unsafe.Sizeof(version)),
			(*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)),
			&outLen, nil, 0,
		)
	})
	if cerr != nil {
		return info, cerr
	}
	return info, ioErr
}

// TestReadKernelRTT 验证 SIO_TCP_INFO 的调用方式和结构体布局。
//
// 布局写错时内核会把 RttUs 之外的内存当 RTT 回填，读出来的值通常离谱地大或恒为
// 某个垃圾常数，所以这里只断言「能读到，且落在合理区间」。回环连接的 RTT 只有
// 几十微秒，内核可能还没采样到（RttUs=0），那种情况按不支持跳过而不是判失败。
func TestReadKernelRTT(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	defer ln.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("拨号失败: %v", err)
	}
	defer conn.Close()
	peer := <-accepted
	defer peer.Close()

	// 来回发几轮，让内核有采样机会。
	buf := make([]byte, 64)
	for i := 0; i < 8; i++ {
		if _, err := conn.Write(buf); err != nil {
			t.Fatalf("写失败: %v", err)
		}
		if _, err := peer.Read(buf); err != nil {
			t.Fatalf("读失败: %v", err)
		}
		if _, err := peer.Write(buf); err != nil {
			t.Fatalf("回写失败: %v", err)
		}
		if _, err := conn.Read(buf); err != nil {
			t.Fatalf("回读失败: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	rtt, ok := readKernelRTT(conn)
	if !ok {
		// 先看是 ioctl 失败还是内核还没采样：两者在调用方看来都是「回退 PING」，
		// 但排查方向完全不同，所以测试里把细节打出来。
		if diag, derr := diagKernelRTT(conn); derr != nil {
			t.Fatalf("回环连接上 SIO_TCP_INFO 失败: %v（回环是支持的，失败多半是 ioctl 码或结构体布局错了）", derr)
		} else {
			t.Logf("ioctl 成功但内核还没采样到 RTT（RttUs=%d, MinRttUs=%d），跳过",
				diag.RttUs, diag.MinRttUs)
		}
		t.Skip("内核还没提供 RTT 样本，调用方会回退到 PING")
	}
	if rtt <= 0 {
		t.Fatalf("RTT 应为正数，实际 %v", rtt)
	}
	// 回环连接的 RTT 在任何正常机器上都不会到秒级；到这个量级说明结构体错位了。
	if rtt > time.Second {
		t.Fatalf("RTT = %v，超出合理范围，结构体布局可能不对", rtt)
	}
	t.Logf("内核 RTT = %v", rtt)
}

// TestReadKernelRTTRealLink 用真实链路验证 SIO_TCP_INFO。
//
// 回环能验证调用方式，但 RTT 只有几十微秒、内核也未必采样；真实链路上读到的值
// 才有工程意义。地址从环境变量取，不配置就跳过 —— 不让单元测试依赖外网。
//
//	$env:ANTAPP_TEST_RTT_LINK="103.142.86.145:62519"; go test ./internal/client -run TestReadKernelRTTRealLink -v
func TestReadKernelRTTRealLink(t *testing.T) {
	addr := os.Getenv("ANTAPP_TEST_RTT_LINK")
	if addr == "" {
		t.Skip("未设置 ANTAPP_TEST_RTT_LINK，跳过真实链路验证")
	}
	conn, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		t.Fatalf("连接 %s 失败: %v", addr, err)
	}
	defer conn.Close()

	// 打一轮数据让内核完成 RTT 采样；握手本身通常已经够了，这里再加一道保险。
	for i := 0; i < 4; i++ {
		if _, err := conn.Write([]byte("x")); err != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	rtt, ok := readKernelRTT(conn)
	if !ok {
		if diag, derr := diagKernelRTT(conn); derr != nil {
			t.Fatalf("真实连接上 SIO_TCP_INFO 失败: %v", derr)
		} else {
			t.Fatalf("ioctl 成功但 RttUs=0（MinRttUs=%d），链路可能还没采样", diag.MinRttUs)
		}
	}
	if rtt <= 0 || rtt > 5*time.Second {
		t.Fatalf("RTT = %v，超出合理范围", rtt)
	}
	t.Logf("真实链路内核 RTT = %v", rtt)
}

// TestStatsPrefersKernelRTT 确认有内核值时优先用它，清零后回退到 PING 中位数。
func TestStatsPrefersKernelRTT(t *testing.T) {
	var s Stats
	s.observeRTT(200 * time.Millisecond)
	if got := s.RTT(); got != 200*time.Millisecond {
		t.Fatalf("没有内核值时应回退 PING 中位数，实际 %v", got)
	}

	s.setKernelRTT(60 * time.Millisecond)
	if got := s.RTT(); got != 60*time.Millisecond {
		t.Fatalf("有内核值时应优先返回它，实际 %v", got)
	}

	s.setKernelRTT(0)
	if got := s.RTT(); got != 200*time.Millisecond {
		t.Fatalf("内核值清零后应回退 PING 中位数，实际 %v", got)
	}
}
