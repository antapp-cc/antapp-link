package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// ncsiProbePath / ncsiProbeBody 是 Windows NCSI 探测的路径与期望内容。
//
// Windows 11 固定用 HTTP 探测（DNS 只用来解析探测服务器地址），Win10 的 Wi-Fi
// 接口也始终走 HTTP；两者都要求 200 + "Microsoft Connect Test"。
const (
	ncsiProbePath       = "/connecttest.txt"
	ncsiProbeBody       = "Microsoft Connect Test"
	ncsiLegacyProbePath = "/ncsi.txt"
	ncsiLegacyProbeBody = "Microsoft NCSI"
)

// startNCSIProbe 在隧道网关上跑一个极小的 NCSI 探测端点。
//
// 客户端连接时会把系统的 ActiveWebProbeHost 指到隧道网关，探测请求因此只走隧道
// 到服务端本机，不再依赖服务端出口到 Akamai（www.msftconnecttest.com 解析到
// 境外 CDN，隧道丢包时 Windows 会误判「无 Internet」，任务栏挂小地球）。
//
// 只监听隧道地址，公网不可达。80 端口被占用时返回错误，由调用方记警告 —— 探针
// 不是隧道功能的一部分，起不来不影响上网，只是任务栏图标少一层保护。
func startNCSIProbe(ctx context.Context, cfg Config, logger *slog.Logger) (func(), error) {
	addr := net.JoinHostPort(cfg.Tunnel.ServerIP, "80")
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	srv := &http.Server{
		Handler:           ncsiProbeHandler(),
		ReadHeaderTimeout: 5 * time.Second,
		// 探测客户端会 keep-alive；不设空闲超时，Shutdown 要等这些连接自己变
		// idle 才能返回，进程退出就可能被拖住。
		IdleTimeout: 30 * time.Second,
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Warn("NCSI 探测端点异常退出", "addr", addr, "err", err)
		}
	}()
	// Shutdown 必须带超时：它要等活跃连接结束，卡住的连接不该拖住进程退出。
	shutdown := func() {
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}
	go func() {
		<-ctx.Done()
		shutdown()
	}()
	return shutdown, nil
}

func ncsiProbeHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(ncsiProbePath, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, ncsiProbeBody)
	})
	// 老 Windows 10（1607 之前）默认仍请求 /ncsi.txt；客户端这次会把路径也一起
	// 归一，这个别名是给没有同步更新的客户端或旧系统留的兼容入口。
	mux.HandleFunc(ncsiLegacyProbePath, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, ncsiLegacyProbeBody)
	})
	return mux
}
