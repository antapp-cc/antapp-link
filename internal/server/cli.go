package server

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/antapp-cc/antapp-link/internal/pki"
	"github.com/antapp-cc/antapp-link/internal/version"
)

const (
	DefaultConfigPath = "/etc/antapp-link/server.json"
)

// Version 是服务端版本号，默认取 internal/version 里的那一个。
//
// 与客户端共用同一个源：分开维护必然有一天忘改一边，两端自报不同版本只会误导排障。
// 留成 var 是因为 -ldflags -X 只能写包级变量；build.ps1 把同一个值同时注进
// client.Version 和 server.Version。
var Version = version.Version

// RunCLI 是 antapp-linkd 的入口，返回进程退出码。
func RunCLI(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	switch args[0] {
	case "init":
		return cmdInit(stdout, stderr, args[1:])
	case "invite":
		return cmdInvite(stdout, stderr, args[1:])
	case "up":
		return cmdUp(stdout, stderr, args[1:])
	case "down":
		return cmdDown(stdout, stderr, args[1:])
	case "run":
		return cmdRun(stdout, stderr, args[1:])
	case "install":
		return Install(stdout, stderr, args[1:])
	case "status":
		return cmdStatus(stdout, stderr, args[1:])
	case "update":
		return cmdUpdate(stdout, stderr, args[1:])
	case "version", "-v", "--version":
		fmt.Fprintf(stdout, "antapp-linkd %s\n", Version)
		return 0
	case "help", "-h", "--help":
		usage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "未知子命令 %q\n\n", args[0])
		usage(stderr)
		return 2
	}
}

func usage(w io.Writer) {
	fmt.Fprint(w, `AntApp Link 服务端

用法: antapp-linkd <子命令> [选项]

子命令:
  init                  生成 CA 与服务端证书，并在配置缺失时写入默认配置
  invite <客户端名>      签发客户端证书，输出连接码（文件 + 单行）
  install               安装为 systemd 服务（需要 root）
  up                    配置 netfilter 规则（需要 root）
  down                  清理 netfilter 规则（需要 root）
  run                   前台运行隧道（systemd 调用）
  status                显示隧道与端口转发状态
  update                检查更新并自动升级（--check 只检查；由 systemd timer 定时调用）
  version               显示版本

通用选项:
  -c <路径>              配置文件，默认 `+DefaultConfigPath+`
  -o <目录>              invite 的连接码输出目录，默认当前目录

典型流程:
  antapp-linkd init
  antapp-linkd invite pi-node-01 -o /root
  antapp-linkd install
  antapp-linkd up
  systemctl start antapp-linkd
`)
}

func newLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

func cmdInit(stdout, stderr io.Writer, args []string) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("c", DefaultConfigPath, "配置文件路径")
	listen := fs.String("listen", "", "隧道监听地址，形如 0.0.0.0:62233（不传则不改）")
	forward := fs.String("forward", "", "转发端口段，形如 31400-31409（不传则不改）")
	network := fs.String("network", "", "隧道网段，形如 10.10.0.0/24（不传则不改）")
	mode := fs.String("mode", "", "数据通道模式：tcp（默认）或 udp（不传则不改）")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	var ov Overrides
	ov.Listen = *listen
	ov.Network = *network
	if *mode != "" {
		if _, err := pki.ParseMode(*mode); err != nil {
			fmt.Fprintf(stderr, "--mode %v\n", err)
			return 2
		}
		ov.Mode = *mode
	}
	if *forward != "" {
		start, end, err := parsePortRange(*forward)
		if err != nil {
			fmt.Fprintf(stderr, "--forward %v\n", err)
			return 2
		}
		ov.ForwardStart, ov.ForwardEnd = start, end
	}

	_, statErr := os.Stat(*cfgPath)
	fresh := errors.Is(statErr, os.ErrNotExist)

	// 配置不存在就按默认值 + 覆盖项生成；已存在则只同步覆盖项，其余字段原样保留。
	// 这样安装脚本重跑是幂等的，也不会把用户手改过的字段冲掉。
	cfg := Default()
	if !fresh {
		loaded, err := LoadConfig(*cfgPath)
		if err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		cfg = loaded
	}
	cfg.ApplyOverrides(ov)

	if err := SaveConfig(*cfgPath, cfg); err != nil {
		fmt.Fprintf(stderr, "写配置失败: %v\n", err)
		return 1
	}
	if fresh {
		fmt.Fprintf(stdout, "已写入默认配置 %s\n", *cfgPath)
	} else {
		fmt.Fprintf(stdout, "已同步配置 %s\n", *cfgPath)
	}

	if err := pki.Init(cfg.PKIDir); err != nil {
		fmt.Fprintf(stderr, "初始化 PKI 失败: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "PKI 就绪      : %s\n", cfg.PKIDir)
	fmt.Fprintf(stdout, "隧道监听      : %s\n", cfg.Listen)
	fmt.Fprintf(stdout, "隧道网段      : %s（服务端 %s / 客户端 %s）\n",
		cfg.Tunnel.Network, cfg.Tunnel.ServerIP, cfg.Tunnel.ClientIP)
	fmt.Fprintf(stdout, "转发端口段    : %d-%d\n", cfg.ForwardPorts.Start, cfg.ForwardPorts.End)
	fmt.Fprintf(stdout, "数据通道      : %s\n", modeLabel(cfg.Mode))
	fmt.Fprintf(stdout, "\n下一步: antapp-linkd invite pi-node-01\n")
	return 0
}

// modeLabel 把配置里的模式变成人读的说明。
func modeLabel(mode string) string {
	if m, err := pki.ParseMode(mode); err == nil && m == pki.ModeUDP {
		return "UDP（控制走 TCP，数据包走 UDP + AES-GCM）"
	}
	return "TCP（TLS 1.3，数据与控制同一条连接）"
}

// parsePortRange 解析 31400-31409 这种形式。
func parsePortRange(s string) (int, int, error) {
	parts := strings.SplitN(s, "-", 2)
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("需要形如 31400-31409 的参数，实际 %q", s)
	}
	start, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	end, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil {
		return 0, 0, fmt.Errorf("端口不是数字: %q", s)
	}
	if start < 1 || end > 65535 || start > end {
		return 0, 0, fmt.Errorf("不是合法的端口区间: %d-%d", start, end)
	}
	return start, end, nil
}

func cmdInvite(stdout, stderr io.Writer, args []string) int {
	// 客户端名必须是第一个参数，剩下的才交给 flag 解析。
	//
	// Go 的 flag 包遇到第一个位置参数就停止解析，所以 `invite pi-node-01 -o /tmp -c conf`
	// 这种最自然的写法里，-o/-c/--server 会被整体当成位置参数而**静默失效**。
	// 把名字摘出来单独处理，才是用户期望的行为。
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(stderr, "用法: antapp-linkd invite <客户端名> [-c 配置] [-o 输出目录] [--server host:port]")
		return 2
	}
	name := args[0]

	fs := flag.NewFlagSet("invite", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("c", DefaultConfigPath, "配置文件路径")
	outDir := fs.String("o", ".", "连接码输出目录")
	serverAddr := fs.String("server", "", "服务端地址 host:port（默认自动探测公网 IP）")
	membersFlag := fs.Int("members", 0, "已废弃：当前版本固定单连接，传任何值都写 1")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}

	cfg, err := LoadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	// 保证 CA 一定存在：直接 invite 而没先 init 的用户不该拿到一个用不了的东西
	if err := pki.Init(cfg.PKIDir); err != nil {
		fmt.Fprintf(stderr, "初始化 PKI 失败: %v\n", err)
		return 1
	}

	addr := *serverAddr
	if addr == "" {
		ip, err := PublicIPv4()
		if err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		_, port, err := net.SplitHostPort(cfg.Listen)
		if err != nil {
			fmt.Fprintf(stderr, "配置里的 listen %q 不合法: %v\n", cfg.Listen, err)
			return 1
		}
		addr = net.JoinHostPort(ip, port)
	}

	// 不指定 --members 时跟随服务端上限：默认就是 4 条，而不是灰度期的单连接。
	// 显式传 1 仍然表示「要单连接」。
	members := *membersFlag
	if members <= 0 {
		members = cfg.Tunnel.MaxMembers
	}
	if members > cfg.Tunnel.MaxMembers {
		members = cfg.Tunnel.MaxMembers
	}

	inv, err := pki.Issue(cfg.PKIDir, name, addr, pki.TunnelParams{
		TunnelIP: cfg.Tunnel.ClientIP,
		Gateway:  cfg.Tunnel.ServerIP,
		Prefix:   cfg.PrefixLen(),
		MTU:      cfg.Tunnel.MTU,
		DNS:      cfg.DNS,
		Mode:     pki.TunnelMode(cfg.Mode),
		Members:  members,
	})
	if err != nil {
		fmt.Fprintf(stderr, "签发失败: %v\n", err)
		return 1
	}
	code, err := inv.Encode()
	if err != nil {
		fmt.Fprintf(stderr, "编码连接码失败: %v\n", err)
		return 1
	}
	raw, err := json.MarshalIndent(inv, "", "  ")
	if err != nil {
		fmt.Fprintf(stderr, "序列化失败: %v\n", err)
		return 1
	}
	if err := os.MkdirAll(*outDir, 0o700); err != nil {
		fmt.Fprintf(stderr, "创建输出目录失败: %v\n", err)
		return 1
	}
	// 文件名固定成 pinode.antapp：它是给节点机双击导入用的，
	// 名字短一点更像「一张配置」，而不是一长串自动生成物。
	// 代价是同一目录下签多个节点会互相覆盖，要并存就 -o 到不同目录。
	path := filepath.Join(*outDir, "pinode.antapp")
	// 私钥含在里面，权限必须收紧
	if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
		fmt.Fprintf(stderr, "写连接码文件失败: %v\n", err)
		return 1
	}

	fmt.Fprintf(stdout, "客户端名      : %s\n", name)
	fmt.Fprintf(stdout, "服务端        : %s\n", addr)
	fmt.Fprintf(stdout, "隧道地址      : %s/%d（网关 %s）\n", cfg.Tunnel.ClientIP, cfg.PrefixLen(), cfg.Tunnel.ServerIP)
	fmt.Fprintf(stdout, "MTU           : %d\n", cfg.Tunnel.MTU)
	if members > 1 {
		fmt.Fprintf(stdout, "并行连接      : %d 条（多连接并发）\n", members)
	} else {
		fmt.Fprintf(stdout, "并行连接      : 1 条（单连接）\n")
	}
	if *membersFlag > members {
		fmt.Fprintf(stdout, "              ↑ 请求 %d 条，但当前版本固定单连接，实际写入 %d\n",
			*membersFlag, members)
	}
	fmt.Fprintf(stdout, "DNS           : %s\n", strings.Join(cfg.DNS, ", "))
	fmt.Fprintf(stdout, "转发端口      : %d-%d（只转 TCP）\n", cfg.ForwardPorts.Start, cfg.ForwardPorts.End)
	fmt.Fprintf(stdout, "连接码文件    : %s\n", path)
	fmt.Fprintf(stdout, "\n单行连接码（发给节点机导入；内含私钥，等同密码）:\n%s\n", code)
	return 0
}

func cmdUp(stdout, stderr io.Writer, args []string) int {
	fs := flag.NewFlagSet("up", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("c", DefaultConfigPath, "配置文件路径")
	force := fs.Bool("force", false, "转发端口被占用时仍然继续（切换端口段的场景）")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, err := LoadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	if err := Up(cfg, newLogger(stderr), *force); err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "netfilter 规则已就绪：%d-%d (TCP) -> %s\n",
		cfg.ForwardPorts.Start, cfg.ForwardPorts.End, cfg.Tunnel.ClientIP)
	return 0
}

func cmdDown(stdout, stderr io.Writer, args []string) int {
	fs := flag.NewFlagSet("down", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("c", DefaultConfigPath, "配置文件路径")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, err := LoadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	if err := Down(cfg, newLogger(stderr)); err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, "netfilter 规则已清理")
	return 0
}

func cmdRun(stdout, stderr io.Writer, args []string) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("c", DefaultConfigPath, "配置文件路径")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, err := LoadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}

	logger := newLogger(stderr)
	// LoadConfig 只在内存里升级旧配置，这里落盘一次：配置文件才不会一直留着旧值，
	// 下次启动也不必重复迁移。写不进去不阻断启动 —— 内存里已经是新值，照常跑。
	if cfg.NeedsSave() {
		if err := SaveConfig(*cfgPath, cfg); err != nil {
			logger.Warn("配置迁移结果落盘失败（本次仍按新值生效）", "err", err)
		} else {
			logger.Info("配置已改写为单连接（max_members=1）")
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := Run(ctx, cfg, logger); err != nil {
		fmt.Fprintf(stderr, "隧道退出: %v\n", err)
		return 1
	}
	return 0
}

func cmdStatus(stdout, stderr io.Writer, args []string) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("c", DefaultConfigPath, "配置文件路径")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, err := LoadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}

	fmt.Fprintf(stdout, "配置文件    : %s\n", *cfgPath)
	fmt.Fprintf(stdout, "监听        : %s\n", cfg.Listen)
	fmt.Fprintf(stdout, "隧道网段    : %s（服务端 %s / 客户端 %s）\n",
		cfg.Tunnel.Network, cfg.Tunnel.ServerIP, cfg.Tunnel.ClientIP)
	fmt.Fprintf(stdout, "MTU         : %d\n", cfg.Tunnel.MTU)
	fmt.Fprintf(stdout, "DNS         : %s\n", strings.Join(cfg.DNS, ", "))
	fmt.Fprintf(stdout, "转发端口    : %d-%d（只转 TCP）\n", cfg.ForwardPorts.Start, cfg.ForwardPorts.End)
	fmt.Fprintf(stdout, "PKI 目录    : %s\n", cfg.PKIDir)

	st, statusErr := ReadStatus()
	running := statusErr == nil && st.Fresh()
	if running {
		fmt.Fprintf(stdout, "\n隧道进程    : 运行中（状态更新于 %s）\n", st.UpdatedAt)
		if st.PID > 0 {
			fmt.Fprintf(stdout, "进程        : PID %d，启动于 %s（实例 %s）\n",
				st.PID, st.StartedAt, st.InstanceID)
		}
		fmt.Fprintln(stdout, fdUsageLine(st))
		fmt.Fprintln(stdout, tunDropsLine(st))
		if line := handshakeLine(st); line != "" {
			fmt.Fprintln(stdout, line)
		}
		if st.Client != "" {
			fmt.Fprintf(stdout, "已接入节点  : %s（自 %s）\n", st.Client, st.ConnectedAt)
			writeSlotStatus(stdout, st)
			if st.JoinFailures > 0 {
				fmt.Fprintf(stdout, "加入失败    : %d 次（达 %d 次会熔断 %v）\n",
					st.JoinFailures, joinMaxFail, joinWindow)
			}
			if st.UDPActive {
				fmt.Fprintf(stdout, "数据通道    : UDP（控制仍走 TCP），收 %d / 发 %d 字节\n",
					st.UDPRxBytes, st.UDPTxBytes)
			}
			writeFlowStatus(stdout, st)
			if st.Goroutines > 0 {
				fmt.Fprintf(stdout, "goroutine   : %d\n", st.Goroutines)
			}
		} else {
			fmt.Fprintln(stdout, "已接入节点  : 无")
		}
	} else if statusErr != nil {
		fmt.Fprintln(stdout, "\n隧道进程    : 状态文件不存在，可能没在运行（systemctl status antapp-linkd）")
	} else {
		fmt.Fprintf(stdout, "\n隧道进程    : 未运行（状态文件已过期，最后更新于 %s）\n", st.UpdatedAt)
	}

	fmt.Fprintf(stdout, "\n端口转发（服务端应答，经隧道转给节点机）:\n")
	switch {
	case !running:
		// 进程状态都不确定，就不能替它宣称端口已在监听
		fmt.Fprintln(stdout, "  转发器      : 状态未知（状态文件未确认隧道进程在运行）")
	case !st.ForwardKnown:
		// 状态文件是升级前那个 daemon 写的，它不认识这两个字段——零值不代表没起来
		fmt.Fprintln(stdout, "  转发器      : 状态未知（状态文件来自旧版本，重启 antapp-linkd 后可确认）")
	case st.ForwardReady:
		fmt.Fprintf(stdout, "  转发器      : 已启动（%d-%d/TCP → %s 同端口）\n",
			cfg.ForwardPorts.Start, cfg.ForwardPorts.End, cfg.Tunnel.ClientIP)
	case st.ForwardError != "":
		fmt.Fprintf(stdout, "  转发器      : 未启动（%s）\n", st.ForwardError)
	default:
		fmt.Fprintln(stdout, "  转发器      : 尚未就绪（隧道进程刚启动，状态还没刷新）")
	}
	// 这批端口对公网开放，互联网扫描器会连上来且不发数据。它们会一直占着搬运
	// 协程（实测同时挂过 25~36 条，服务端 goroutine 从 28 涨到 138），所以把在途
	// 数摆出来 —— 异常增长时不用再手工数 ss。
	if st.ForwardActive > 0 || st.ForwardRejected > 0 {
		fmt.Fprintf(stdout, "  在途连接    : %d 条（本次启动累计 %d 条，超限拒绝 %d 条）\n",
			st.ForwardActive, st.ForwardTotal, st.ForwardRejected)
		if st.ForwardSwept > 0 {
			fmt.Fprintf(stdout, "  静默清理    : 上轮清掉 %d 条（超过 %v 无数据）\n",
				st.ForwardSwept, relayIdleTimeout)
		}
	}
	// 「端口在监听」不等于「转发能用」：节点机没接入时转发器会立刻关掉外部连接，
	// 而不是让它挂到拨号超时。不写这一句，运维看到端口开着会以为转发是好的。
	fmt.Fprintln(stdout, "  注意：节点机未接入时，外部连接会被立即关闭（不挂超时）")
	if st.UDPForwardPackets > 0 || st.UDPForwardBytes > 0 || st.UDPForwardActive > 0 || st.UDPForwardRefused > 0 {
		fmt.Fprintf(stdout, "  UDP 转发    : 累计 %d 包 / %d 字节，在途会话 %d（上限 %d，累计拒建 %d，31400-31409/udp）\n",
			st.UDPForwardPackets, st.UDPForwardBytes, st.UDPForwardActive, udpForwardMaxSessions, st.UDPForwardRefused)
	}
	return 0
}

// fdUsageLine 报 fd 预算。读不到时明说未知：写 «0 个» 会让人以为一切正常。
func fdUsageLine(st Status) string {
	if !st.FDKnown {
		return "文件描述符  : 未知（读不到 /proc/self/fd 或 limits）"
	}
	limit := strconv.FormatInt(st.FDLimit, 10)
	if st.FDLimit < 0 {
		limit = "unlimited"
	}
	return fmt.Sprintf("文件描述符  : %d / %s（LimitNPROC 再大也替代不了 fd 预算）", st.FDUsed, limit)
}

// tunDropsLine 报网卡各层的丢包。txqueuelen=2000 只是待测缓冲，
// 真正卡没卡死要看这里的 dropped 在不在涨。
func tunDropsLine(st Status) string {
	if !st.TUNDropsKnown {
		return "TUN 丢包    : 未知（这次没读到 ip -s link）"
	}
	return fmt.Sprintf("TUN 丢包    : 收 %d / 发 %d（ip -s link 的 dropped）",
		st.TUNRxDropped, st.TUNTxDropped)
}

// handshakeLine 只在有数据时显示：服务端没被握手冲击过就别占一行。
func handshakeLine(st Status) string {
	if st.HandshakeInFlight == 0 && st.HandshakePeak == 0 && st.HandshakeRefused == 0 {
		return ""
	}
	return fmt.Sprintf("TLS 握手    : 当前 %d，峰值 %d，拒绝 %d 次（并发上限 %d）",
		st.HandshakeInFlight, st.HandshakePeak, st.HandshakeRefused, handshakeMaxConcurrent)
}

func writeFlowStatus(stdout io.Writer, st Status) {
	if st.FlowSize == 0 && st.FlowFallbackSize == 0 && !st.FlowOverflowed && st.FlowOverflowDeadSelections == 0 {
		return
	}
	fmt.Fprintf(stdout, "流表        : %d/%d（回退 %d 次含重复包，回收 %d），每槽 %v\n",
		st.FlowSize, st.FlowMax, st.FlowFallback, st.FlowReclaim, st.FlowPerSlot)
	// 只有真有旁路/溢出信息时才印第二行：健康会话每次 status 多一行恒零噪音没有意义。
	if st.FlowFallbackSize != 0 || st.FlowOverflowed || st.FlowOverflowDeadSelections != 0 {
		fmt.Fprintf(stdout, "流表旁路    : %d 条，溢出锁存 %t，固定哈希选中非存活槽 %d 次（非实际丢包数）\n",
			st.FlowFallbackSize, st.FlowOverflowed, st.FlowOverflowDeadSelections)
	}
}

func writeSlotStatus(w io.Writer, st Status) {
	if st.Members > 1 {
		fmt.Fprintf(w, "并行连接    : %d/%d 条存活\n", st.LiveMembers, st.Members)
	}
	for _, sl := range st.Slots {
		line := fmt.Sprintf("  槽 %d        : 收 %d 字节，发 %d 字节", sl.Slot, sl.RxBytes, sl.TxBytes)
		if sl.Drops > 0 {
			line += fmt.Sprintf("，丢批 %d", sl.Drops)
		}
		if sl.QueueDepth > 0 || sl.PendingBytes > 0 {
			line += fmt.Sprintf("，队列 %d 批，待写/写中 %d 字节", sl.QueueDepth, sl.PendingBytes)
		}
		fmt.Fprintln(w, line)
	}
}
