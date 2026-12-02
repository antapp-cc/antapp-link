//go:build !windows

package client

import (
	"net"
	"time"
)

// readKernelRTT 在非 Windows 平台没有对应实现：隧道客户端只有 Windows 构建，
// 这里给个恒 false 的桩让跨平台编译和测试通过，调用方会自动回退到 PING/PONG。
func readKernelRTT(net.Conn) (time.Duration, bool) { return 0, false }
