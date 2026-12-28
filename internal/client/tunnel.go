package client

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	mathrand "math/rand"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/antapp-cc/antapp-link/internal/pki"
	"github.com/antapp-cc/antapp-link/internal/proto"
)

const (
	pingInterval = 10 * time.Second
	// deadAfter 必须显著大于 slotWriteTimeout：单连接模式（members=1）下数据也走槽 0，
	// 一个数据批最长能占住那条连接的写锁 10 秒，心跳只能排在它后面。60 秒的判死线留了
	// 六倍余量，连续几个慢批也不会把好好的会话自己判死重连。
	deadAfter = 60 * time.Second
	// handshakeTimeout 同时管 dial、TLS 握手、等 HELLO_ACK 三段，取的是三者的公共上限。
	//
	// 从 15 秒放宽到 30 秒，依据是高丢包跨境链路的实测：RTT 250ms、丢包 16% 时这三段
	// 每一步都得靠 TCP 重传才过得去，累计轻易超过 15 秒。晚高峰一小时内 9 次连接尝试、
	// 0 次建成会话，报错是 dial i/o timeout —— 不是对端拒绝，是自己放弃太早。
	//
	// 客户端跑在 Windows 上，SYN 重传节奏由 Windows 内核决定（约 3 秒起步、二十来秒
	// 放弃），Linux 的 tcp_syn_retries 管不到它 —— 服务端那台才是 Linux，两者的参数
	// 不能混起来当依据。
	//
	// 服务端 server.handshakeTimeout 必须同步放宽：在 accept 之后的 TLS 握手与 HELLO 段，
	// 超时取双方最小值，一方先到就会把本来能建成的连接掐掉（客户端看到的是「连接被重置」
	// 而不是超时）。
	handshakeTimeout = 30 * time.Second
	// memberHandshakeTimeout 是成员连接一次建连（dial + TLS + 两个 ACK）的总预算。
	//
	// 不复用 handshakeTimeout：成员断了会退避重拨，它属于「补齐」而不是「首次建立」，
	// 三段各 30 秒意味着一轮失败最坏拖 90 秒，违背「成员断开后 30 秒内补齐」的设计目标
	// （docs/superpowers/specs/2026-10-01-multi-tcp-concurrency.md）。用一个总预算把
	// 三段合计封住，长尾才有界。
	//
	// 取 20 秒而不是更短：这三段在丢包链路上每段都要重传（间隔 1s/2s/4s 递增），12 秒在
	// 严重丢包时可能一次都建不起来；20 秒仍留在一「30 秒内补齐」的单次边界之内。
	memberHandshakeTimeout = 20 * time.Second
	readBufferSize         = 65535
	protoVersion           = 1

	// maxMembers 是单会话允许的并行连接数上限（与连接码、服务端 max_members 同界）。
	maxMembers = 4
)

// Device 是虚拟网卡。Windows 上是 Wintun，其它平台是桩实现。
//
// 网卡这边只做「读写原始 IP 包」一件事：包交给操作系统内核的 TCP/IP 栈处理，
// 所以客户端不需要用户态协议栈，也不需要端口转发器。
type Device interface {
	Read(p []byte) (int, error)
	// TryRead 非阻塞收割一个已就绪的包：无包立即返回 (0, nil)，不等待。
	// 供写合并使用；实现方不支持时返回 (0, ErrNoTryRead)。
	TryRead(p []byte) (int, error)
	Write(p []byte) (int, error)
	Name() string
	Close() error
}

// ErrNoTryRead 表示设备不支持非阻塞读（写合并自动退化为单包模式）。
var ErrNoTryRead = errors.New("client: 设备不支持 TryRead")

// Ack 是服务端 HELLO_ACK 的内容。
type Ack struct {
	TunnelIP string   `json:"tunnel_ip"`
	Gateway  string   `json:"gateway"`
	Prefix   int      `json:"prefix"`
	MTU      int      `json:"mtu"`
	MSS      int      `json:"mss"`
	DNS      []string `json:"dns"`
	Members  int      `json:"members,omitempty"` // 服务端批准的并行连接数（0/1=单连接）
}

type Stats struct {
	Connected atomic.Bool
	RxBytes   atomic.Uint64
	// TxBytes 是「网卡读到、尝试发送」的字节数，保持原语义（界面显示的是它）。
	// 队列满丢掉的包也算在里面，所以它是上界，不是真正发出去的量。
	TxBytes atomic.Uint64
	// TxWritten 是真正写进外层连接的字节数（含每帧 4 字节帧头），由写循环在
	// Write 成功后累加。它和 TxBytes（纯载荷）不是同一口径，别直接相减；
	// 排「面板显示在发、对方却收不到」时看丢弃字节的统计。
	TxWritten atomic.Uint64
	// TxQueued 是成功投递进每槽写队列的字节数。它和 TxWritten 的差额是「进了队列
	// 但还没写出或写失败」的部分。UDP 模式不经槽队列，该值恒为 0，看 TxWritten。
	TxQueued atomic.Uint64
	RTTNanos atomic.Int64

	// kernelRTTNanos 是从控制连接的内核 TCP_INFO 读到的平滑 RTT；0 表示这个平台
	// 或这条连接读不到，此时回退到 PING/PONG 样本的中位数。
	kernelRTTNanos atomic.Int64

	rttMu   sync.Mutex
	rttRing [rttSamples]int64
	rttPos  int
	rttLen  int
}

// rttSamples 是 RTT 的采样窗口。取中位数：链路偶发丢包触发 TCP 重传时，单次测量
// 会多出一个 RTO（Linux 最早 200ms），5 个样本里坏掉 1-2 个不改变中位数。
const rttSamples = 5

// observeRTT 记录一次往返耗时。
func (s *Stats) observeRTT(d time.Duration) {
	v := int64(d)
	s.RTTNanos.Store(v)
	s.rttMu.Lock()
	s.rttRing[s.rttPos] = v
	s.rttPos = (s.rttPos + 1) % rttSamples
	if s.rttLen < rttSamples {
		s.rttLen++
	}
	s.rttMu.Unlock()
}

// setKernelRTT 记录内核提供的平滑 RTT。传 0 表示这条连接读不到，回退 PING 口径。
func (s *Stats) setKernelRTT(d time.Duration) {
	s.kernelRTTNanos.Store(int64(d))
}

// RTT 优先返回内核的平滑 RTT，读不到时回退到最近若干次 PING/PONG 的中位数。
//
// 优先内核值：它的 SRTT 由内核做指数平滑，单次重传不会把它拉高，最接近链路真实
// 往返。回退的中位数解决的是另一件事 —— 应用层单次往返撞上 TCP 重传时要多等一个
// RTO（200ms 起），旧实现直接覆盖并保持到下一次心跳（15 秒），面板数字比 ping 的
// 链路延迟高出三倍，看着像隧道本身慢。
func (s *Stats) RTT() time.Duration {
	if v := s.kernelRTTNanos.Load(); v > 0 {
		return time.Duration(v)
	}

	// 面板每秒都会读这个值，用栈上数组 + 泛型排序，避免每次调用都分配和走反射。
	var vals [rttSamples]int64
	s.rttMu.Lock()
	n := s.rttLen
	copy(vals[:n], s.rttRing[:n])
	s.rttMu.Unlock()

	if n == 0 {
		return 0
	}
	slices.Sort(vals[:n])
	return time.Duration(vals[n/2])
}

// Backoff 返回第 attempt 次重连前的基准等待时长（attempt 从 0 开始，不含抖动）。
// 实际等待请用 BackoffJitter，把节点机的重连时刻错开，避免同时惊群冲击服务端。
func Backoff(attempt int) time.Duration {
	const (
		base = 10 * time.Second
		cap  = 3 * time.Minute
	)
	if attempt <= 0 {
		return base
	}
	if attempt > 5 {
		return cap
	}
	d := base << attempt
	if d > cap {
		return cap
	}
	return d
}

// backoffRandInt63n 供测试注入固定随机源。
var backoffRandInt63n = mathrand.Int63n

// BackoffJitter 在 Backoff 基准值上加 ±20% 随机抖动。
//
// 无抖动时，服务端一次重启后几十台节点机会在同一个第 10 秒、第 20 秒、第 40 秒
// 一起回连，形成周期性惊群；抖动后各节点天然错开。抖动幅度上下限对称，均值不变。
func BackoffJitter(attempt int) time.Duration {
	base := Backoff(attempt)
	spread := int64(base / 5) // ±20%
	return base + time.Duration(backoffRandInt63n(2*spread+1)-spread)
}

// sessionRetryDelay 决定一次会话结束后等多久重拨。
//
//   - 定期重建（errScheduledRecycle）：主动换端口，用短退避 recycleDelay；
//   - 会话中途 UDP 数据面被动失效（errUDPChannelDead）：第一次给短退避 recycleDelay
//     尽快恢复；若随后连续失败（attempt 递增），说明 UDP 很可能正被持续限速/封堵，
//     必须逐级走常规退避（10s/20s/40s…），防止无限以每 3 秒一轮打 TLS 握手；
//   - 启动阶段 UDP 探测失败不会包装 errUDPChannelDead，直接走常规退避加抖动。
func sessionRetryDelay(attempt int, err error) time.Duration {
	if errors.Is(err, errScheduledRecycle) {
		return recycleDelay
	}
	if errors.Is(err, errUDPChannelDead) {
		if attempt <= 0 {
			return recycleDelay
		}
		return BackoffJitter(attempt - 1)
	}
	return BackoffJitter(attempt)
}

// sessionStableAfter 是一次连接「算真正可用」的最短存活时间。只完成握手就清零
// 退避会让被服务端立刻取代/关闭的连接固定每 10 秒重连一次，永远退不出这个节拍。
const sessionStableAfter = 30 * time.Second

func sessionResetsBackoff(connected bool, uptime time.Duration) bool {
	return connected && uptime >= sessionStableAfter
}

// nextBackoffAttempt 返回等待下一次重连前应推进到的退避档位。主动定期重建
// 不是失败，不能让后续真正的断线从更大的退避起步。
func nextBackoffAttempt(attempt int, err error) int {
	if errors.Is(err, errScheduledRecycle) || attempt >= 10 {
		return attempt
	}
	return attempt + 1
}

// DropStats 按原因分类的上行丢包计数。
//
// 以前只有一个 pktDrops，涨上去分不清是网卡读循环跟不上、目标槽是空的、还是某条
// 成员连接的写队列满了 —— 三种原因的修法完全不同。Codex 分析第 14 节也指出，
// 按原因分类是定位「线路问题 vs 本机问题 vs 应用问题」的前提。
type DropStats struct {
	// PktChFull 是网卡读到的包进不了 pktCh（读循环比分发快，下行处理跟不上）。
	PktChFull atomic.Int64
	// EmptySlot 是批次的目标槽是空的（成员断了或正在补拨）。
	EmptySlot atomic.Int64
	// SlotQueueFull 是槽位在、但该槽的写队列满（那条成员写不动）。
	SlotQueueFull atomic.Int64
	// MemberDrop 是成员连接被摘掉的次数（含主动摘除与对端断开）。
	MemberDrop atomic.Int64
	// StaleBatch 是连接已替换或会话已关闭而丢弃的旧批次。
	StaleBatch atomic.Int64
	// UplinkBytes 是上述各类原因丢弃的上行字节总数。包数按原因分，字节数只记总量：
	// 量级够判断「丢的是零头还是大头」，再细就得看包数分布了。
	UplinkBytes atomic.Int64
}

type Tunnel struct {
	inv   pki.Invite
	dev   Device
	log   *slog.Logger
	Stats Stats

	// Drops 是上行丢包的分原因计数，长期持平才算健康。
	Drops DropStats

	// RebuildDevice 在适配器被外力干掉时由重连循环调用（App 注入完整重连）。
	// 它会 cancel 本循环，所以调用后循环直接退出；nil 则退回普通退避重试。
	RebuildDevice func()

	// wake 在网络出口迁移时被 watcher 触发：把重连从「最长 3 分钟退避」变成
	// 「网络一恢复立刻试」。带缓冲，连续多次通知合并成一次。
	wake chan struct{}

	// attemptMu 串行化当前建连尝试的 cancel 登记与 ReconnectNow：迁移通知不能在
	// 「还没登记取消函数」的窗口里被漏掉。ReconnectNow 只取消一次 attempt，
	// 不直接碰连接对象，dial / TLS / HELLO / UDP probe / sess.run 都会随之退出。
	attemptMu     sync.Mutex
	attemptCancel context.CancelFunc
	reconnectSeq  atomic.Uint64

	// Trace 是联调用的顺序追踪（nil = 关闭，零开销）。它记录每个包的槽位，
	// 用来断言「同一内层流始终走同一条外层连接」。
	Trace *OrderTracer

	// pktCh 是网卡读循环与「当前会话」之间的包管道。
	//
	// 读循环只有一条、由 Tunnel 持有：Wintun 的 Read 是阻塞的，如果每个会话各起一条，
	// 会话结束时那条 goroutine 会一直卡在 Read 里，直到下一个包到来才退出 —— 反复重连
	// 就积累一堆旧 reader，而且它们还会和新会话抢同一个网卡上的包（表现为重连后偶发
	// 首包丢失）。把读循环提到这一层，会话怎么重拨都只有这一条。
	pktCh chan []byte

	// readErr 承接读循环的致命错误。
	//
	// 没有它的话，设备读失败只是让 readPump 自己 return：控制连接照常收发心跳，
	// 面板显示在线、延迟也正常，但上行早就停止搬运了 —— 直到别的方向偶然报错才重连。
	// 带缓冲 1：读循环挂掉后塞一次就退出，不会阻塞。
	readErr chan error

	// udpCh 指向当前会话的 UDP 数据通道（UDP 模式才有），会话结束清空。
	//
	// 存在的理由：界面要能区分「控制连接在、数据面已经不通」。UDP 模式下控制走 TCP，
	// 光看 Stats.Connected 会一直显示「已连接」，而业务包早就发不出去了。
	udpCh atomic.Pointer[udpChannel]

	// slotDepth / slotDepthPeak 是每槽上行队列的当前深度与采样区间峰值。
	//
	// 「丢了多少」看不出「队列有多深」：深度长期贴顶说明瓶颈在那条成员连接，而不在
	// 网卡读循环。放在 Tunnel 而不是会话里：会话重拨时统计不该清零，否则 10 分钟
	// 采样会周期性地只看到刚建连的 0。
	slotDepth     [maxMembers]atomic.Int64
	slotDepthPeak [maxMembers]atomic.Int64

	// flow 指向当前会话的流表，供 10 分钟状态日志读占用与满表回退次数。
	// 会话收尾时清空，别让日志读到已结束会话的旧表。
	flow atomic.Pointer[proto.FlowTable]

	// session 指向当前活动会话，供 SlotDepthReport 直接读各槽队列的实时长度。
	// 只靠入队时采样的话，写协程消费之后深度会停在旧值 —— 把「已经排空」误报成
	// 「还在排队」。
	activeSession atomic.Pointer[clientSession]
}

func NewTunnel(inv pki.Invite, dev Device, logger *slog.Logger) *Tunnel {
	if logger == nil {
		logger = slog.Default()
	}
	// pktCh 缓冲要够深。
	//
	// 这里是"网卡读"和"会话发送"之间唯一的缓冲。发送侧是单协程，每轮都要等
	// flushBatch 的 TLS 写完成（几毫秒）；缓冲只有 64 个包（约 96 KB）时，在 100 Mbps
	// 链路上只够撑 7 毫秒 —— 一次抖动就溢出，读循环只能丢包。实测连接建立后 30 秒
	// 就能丢到 100 个，而且流量越大丢得越凶。
	//
	// 2048 个包约 3 MB，在 100 Mbps 下能吸收 240 ms 的抖动，足以覆盖 TLS 写的抖动和
	// 调度延迟。丢包本就是最后的保护手段，不该在正常负载下频繁触发。
	const pktQueueDepth = 2048
	return &Tunnel{inv: inv, dev: dev, log: logger, wake: make(chan struct{}, 1),
		pktCh: make(chan []byte, pktQueueDepth), readErr: make(chan error, 1)}
}

// Kick 只负责把正在退避等待的 Run 叫醒，不会打断活着的建连或会话。
func (t *Tunnel) Kick() {
	t.signalWake()
}

func (t *Tunnel) signalWake() {
	select {
	case t.wake <- struct{}{}:
	default:
	}
}

func (t *Tunnel) drainWake() {
	for {
		select {
		case <-t.wake:
		default:
			return
		}
	}
}

// ReconnectNow 在网络出口已实际迁移后取消当前建连尝试（含已建立的会话），
// 让 Run 立刻开始一次新连接。
//
// 不能只在 activeSession 上 closeAll：dial、TLS 握手、等 HELLO_ACK 和 UDP probe
// 阶段还没有 activeSession，必须取消整个 attempt context 才能立刻退出。
// 每次通知递增 reconnectSeq，Run 据此把这次主动取消与普通断线区分开：不记失败、
// 不推进退避，也不会把本次的 wake 令牌留到下一会话再偷跑一次退避。
func (t *Tunnel) ReconnectNow() {
	t.attemptMu.Lock()
	t.reconnectSeq.Add(1)
	cancel := t.attemptCancel
	if cancel == nil {
		t.signalWake() // Run 正在退避等待；没有 attempt 可取消
	}
	t.attemptMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// recordSlotDepth 记一次某槽的写队列深度，并抬高采样区间峰值。
func (t *Tunnel) recordSlotDepth(k, depth int) {
	if k < 0 || k >= len(t.slotDepth) {
		return
	}
	d := int64(depth)
	t.slotDepth[k].Store(d)
	for {
		p := t.slotDepthPeak[k].Load()
		if d <= p || t.slotDepthPeak[k].CompareAndSwap(p, d) {
			return
		}
	}
}

// SlotDepthReport 返回各槽当前深度与自上次调用以来的峰值，并把峰值重置为当前值。
// 调用方是 10 分钟一次的状态日志：不重置的话峰值会跨窗口累积，看不出「最近一次
// 采样区间里有没有接近满队」。
//
// 当前深度直接读活动会话的队列长度，不走采样值：入队时的记录在写协程消费后不会
// 自动下降。峰值仍由 recordSlotDepth 在入队/丢弃时维护。
func (t *Tunnel) SlotDepthReport() (current, peak []int64) {
	sess := t.activeSession.Load()
	current = make([]int64, len(t.slotDepth))
	peak = make([]int64, len(t.slotDepth))
	for i := range t.slotDepth {
		c := t.slotDepth[i].Load()
		if sess != nil && i < len(sess.slotTx) {
			c = int64(len(sess.slotTx[i]))
		}
		current[i] = c
		peak[i] = t.slotDepthPeak[i].Swap(c)
	}
	return current, peak
}

// SlotPendingReport 返回每槽「队列中 + 正在写」的字节数和槽级丢批累计，供 10 分钟
// 状态行输出。
func (t *Tunnel) SlotPendingReport() (pendingBytes, drops []int64) {
	sess := t.activeSession.Load()
	pendingBytes = make([]int64, len(t.slotDepth))
	drops = make([]int64, len(t.slotDepth))
	if sess == nil {
		return pendingBytes, drops
	}
	for i := range sess.slotTx {
		pendingBytes[i] = sess.slotPendingBytes[i].Load()
		drops[i] = sess.slotQueueDrops[i].Load()
	}
	return pendingBytes, drops
}

// FlowSnapshot 返回当前会话的流表；没有活动会话时为 nil。
func (t *Tunnel) FlowSnapshot() *proto.FlowTable { return t.flow.Load() }

// SlotSilenceReport 返回每槽距上次收到帧的秒数，-1 表示这条连接还没收到过任何帧。
//
// 「用着用着没网」的事后现场：如果某条成员槽的静默时长在故障前就一路涨上去，
// 说明那条连接的下行早就断了（而不是整个网络的问题）；槽 0 的静默时长同时是
// 控制连接的心跳余量，接近 deadAfter 就该重连。
func (t *Tunnel) SlotSilenceReport() []int64 {
	sess := t.activeSession.Load()
	if sess == nil {
		return nil
	}
	out := make([]int64, len(sess.slotSeen))
	for k := range sess.slotSeen {
		v := sess.slotSeen[k].Load()
		// 槽 0 的帧由 pumpFromTunnel 处理，只刷新 ctrlSeen（心跳判死的依据），
		// 不经过 dialMember 的 touchSlot —— 报告里要拿它顶上，否则永远是 -1。
		if k == 0 {
			v = sess.ctrlSeen.Load()
		}
		if v == 0 {
			out[k] = -1
			continue
		}
		out[k] = int64(time.Since(time.Unix(0, v)).Seconds())
	}
	return out
}

// sessionEndInfo 把会话结束的错误归类成日志级别和人话原因，
// 让「会话结束」这行日志一眼能看出断线是什么造成的。
func sessionEndInfo(err error) (slog.Level, string) {
	// 到点主动重建不是故障，级别压到 Info：否则每 8 小时亮一个 ▲，
	// 用户会以为链路出了问题，反而来问「为什么老是断」。
	if errors.Is(err, errScheduledRecycle) {
		return slog.LevelInfo, "定期重建连接（重置连接状态），不是故障"
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "EOF"):
		// 对端干净关闭：典型为云服重启或部署新版本
		return slog.LevelInfo, "服务端关闭（云服重启/部署新版）"
	case strings.Contains(msg, "unreachable"):
		return slog.LevelWarn, "网络不可达（本机网络变动或出口中断）"
	case strings.Contains(msg, "refused"):
		return slog.LevelWarn, "连接被拒绝（服务端未运行或端口未放行）"
	case strings.Contains(msg, "timeout"):
		return slog.LevelWarn, "网络超时"
	case strings.Contains(msg, "UDP 数据通道"):
		// 数据面失效但控制连接还在：会话不等用户发包就会重建
		return slog.LevelWarn, "UDP 数据通道失效（正在重建）"
	case strings.Contains(msg, "reset"):
		return slog.LevelWarn, "连接被重置"
	default:
		// 其余交给统一映射：Windows 的 syscall 长文案（如 wsarecv 的超时整句）
		// 只有它认得出，认出来就不必在这行再摆一串英文原文
		return slog.LevelWarn, connBrokenReason(err)
	}
}

// connBrokenReason 把连接断开的原始 error 翻成一句人话。
// 按原文匹配是因为 Windows 的 syscall 文案很长、且不含 timeout 这类关键词；
// 认不出来就返回空串，不编原因。
func connBrokenReason(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "use of closed network connection"):
		return "本端关闭"
	case strings.Contains(msg, "did not properly respond after a period of time"),
		strings.Contains(msg, "host has failed to respond"),
		strings.Contains(msg, "i/o timeout"),
		strings.Contains(msg, "timed out"):
		return "对端无响应"
	case strings.Contains(msg, "forcibly closed"),
		strings.Contains(msg, "connection reset"),
		strings.Contains(msg, "connection abort"):
		return "对端重置"
	case strings.Contains(msg, "eof"):
		return "正常关闭"
	case strings.Contains(msg, "unreachable"):
		return "网络不可达"
	case strings.Contains(msg, "refused"):
		return "连接被拒绝"
	case strings.Contains(msg, "address already in use"):
		return "端口占用"
	case strings.Contains(msg, "didn't provide a certificate"),
		strings.Contains(msg, "certificate required"):
		return "对端无证书"
	case strings.Contains(msg, "bad certificate"),
		strings.Contains(msg, "unknown authority"):
		return "证书不受信"
	case strings.Contains(msg, "certificate has expired"):
		return "证书已过期"
	case strings.Contains(msg, "broken pipe"):
		return "对端已断开"
	case strings.Contains(msg, "no route to host"):
		return "无路由"
	default:
		return ""
	}
}

// connLogAttrs 组装断开日志的字段，认不出原因时才附上原始 error（它是英文）。
func connLogAttrs(err error, conn net.Conn, attrs ...any) []any {
	reason := connBrokenReason(err)
	out := append([]any{}, attrs...)
	if reason == "" {
		// 认不出来也给它一句中文，别让界面上直接出现英文原文。
		// 原始错误仍附在后面：真排查的人需要它，普通用户看前面的中文就够了。
		reason = "原因不明"
	}
	out = append(out, "reason", reason)
	if conn != nil {
		out = append(out, "local", conn.LocalAddr(), "remote", conn.RemoteAddr())
	}
	if connBrokenReason(err) == "" {
		out = append(out, "err", err)
	}
	return out
}

// Run 保持隧道可用，断线自动重连，直到 ctx 结束。
//
// 网卡与路由在整个过程中保持不动：隧道断掉时靠「原默认路由仍在、只是 metric 更高」
// 自动回落到本地线路，不会整机断网。
func (t *Tunnel) Run(ctx context.Context) error {
	// 内部 ctx：读循环挂掉时取消它，把正在跑的会话一起叫停。
	//
	// 不让 readPump 自己 return 就完事的原因：控制连接还在收发心跳，面板显示在线、
	// 延迟也正常，而上行早就停止搬运了 —— 用户看到的是「一连上但什么都打不开」。
	runCtx, cancelRead := context.WithCancel(ctx)
	defer cancelRead()

	// 唯一的网卡读循环：整个 Tunnel 生命周期只起这一次
	go t.readPump(runCtx, cancelRead)

	attempt := 0
	t.attemptMu.Lock()
	handledReconnect := t.reconnectSeq.Load()
	t.drainWake() // 进入 Run 前遗留的令牌已被这次立即尝试覆盖，别让它污染后续退避
	t.attemptMu.Unlock()
	for {
		if ctx.Err() != nil {
			return nil
		}
		// 读循环挂掉要优先处理，不能让「控制连接还在线」掩盖上行停摆
		if rerr := t.takeReadError(); rerr != nil {
			if t.RebuildDevice != nil {
				t.log.Warn("网卡读取失败（上行搬运已停），自动重建设备并重连", "err", rerr)
				go t.RebuildDevice()
				return nil
			}
			t.log.Error("网卡读取失败且无法重建设备，隧道退出", "err", rerr)
			return rerr
		}
		if ctx.Err() != nil {
			return nil
		}

		// 迁移通知和 attempt 的 cancel 登记在同一把锁下：ReconnectNow 要么看到
		// cancel 并打断这次尝试，要么把序号留给下面开始的下一次尝试，不会漏。
		t.attemptMu.Lock()
		if seq := t.reconnectSeq.Load(); seq != handledReconnect {
			handledReconnect = seq
			attempt = 0
			t.drainWake()
		}
		attemptCtx, cancelAttempt := context.WithCancel(runCtx)
		t.attemptCancel = cancelAttempt
		t.attemptMu.Unlock()

		connected, uptime, err := t.session(attemptCtx)

		t.attemptMu.Lock()
		t.attemptCancel = nil
		reconnected := t.reconnectSeq.Load() != handledReconnect
		if reconnected {
			handledReconnect = t.reconnectSeq.Load()
			attempt = 0
			t.drainWake()
		}
		t.attemptMu.Unlock()
		cancelAttempt()

		if ctx.Err() != nil {
			return nil
		}
		if reconnected {
			// 主动迁移取消的尝试不算失败，也不打“会话结束”告警。
			continue
		}
		if sessionResetsBackoff(connected, uptime) {
			// 稳定用过才重置退避：握手完立刻被踢也会返回 connected=true，不能让它
			// 把 attempt 清零成固定 10 秒一轮的互踢。
			attempt = 0
		}
		// 定期重建与 UDP 数据面失效都用短退避：两者都是本端主动关掉了连接（不存在对端
		// 残留 TCP 状态需要清理），干等 10 秒起步只会白白拉低 uptime —— 这段时间里
		// 外部 Pi 节点与入站转发都是断的，3 秒足够走完 TLS 握手和 JOIN。
		retryIn := sessionRetryDelay(attempt, err)
		if err != nil {
			// 适配器被外力干掉（系统停用/移除/驱动重置）时，重拨 TCP 救不了 ——
			// 必须重建整个设备与网络配置。交给 App 的完整重连，本循环随之退出。
			if errors.Is(err, ErrAdapterDead) && t.RebuildDevice != nil {
				t.log.Warn("虚拟网卡失效（被停用或移除），自动重建设备")
				go t.RebuildDevice()
				return nil
			}
			lvl, reason := sessionEndInfo(err)
			// 同样不摆英文原文：认得出原因就只给中文，认不出才附 err 当线索
			args := []any{"reason", reason, "retry_in", retryIn}
			if reason == "" {
				args = append(args, "err", err)
			}
			t.log.Log(ctx, lvl, "会话结束", args...)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-runCtx.Done():
			// 读循环挂了：回到循环顶部走错误处理，不要在这里当成一次普通断线
			continue
		case <-t.wake:
			// 网络出口刚迁移完（watcher 通知），立刻重试而不是干等退避计时
			if t.reconnectSeq.Load() != handledReconnect {
				t.attemptMu.Lock()
				handledReconnect = t.reconnectSeq.Load()
				t.drainWake()
				t.attemptMu.Unlock()
				attempt = 0
				continue
			}
		case <-time.After(retryIn):
		}
		attempt = nextBackoffAttempt(attempt, err)
	}
}

// UDPState 报告 UDP 数据面的状态。
//
// enabled=false 表示这条隧道走的是 TCP 成员连接（healthy 无意义）。
// enabled=true 时 healthy 反映 UDP 心跳是否还在 udpDeadAfter 内 —— 控制连接再好，
// 只要它 false，业务包就已经发不出去了，界面不能继续报「已连接」。
func (t *Tunnel) UDPState() (enabled, healthy bool) {
	u := t.udpCh.Load()
	if u == nil {
		return false, false
	}
	if u.isClosed() {
		return true, false
	}
	idle := time.Since(time.Unix(0, u.lastRx.Load()))
	return true, idle < udpDeadAfter
}

// takeReadError 非阻塞取读循环的致命错误（没有就返回 nil）。
func (t *Tunnel) takeReadError() error {
	select {
	case err := <-t.readErr:
		return err
	default:
		return nil
	}
}

// readPump 是全局唯一的网卡读循环。
//
// 它不属于任何会话：读到包就塞进 pktCh，由当前会话取走。这样会话怎么重拨都不会
// 积累旧 reader，也不会有旧会话抢走新会话的首包。读失败要上报 —— 设备坏了，重拨
// TCP 救不了，得靠 App 的完整重连（RebuildDevice）。
func (t *Tunnel) readPump(ctx context.Context, onFatal context.CancelFunc) {
	buf := make([]byte, readBufferSize)
	report := func(err error) {
		// 带缓冲 1 且只塞一次：读循环随后就退出，不会再写
		select {
		case t.readErr <- err:
		default:
		}
		// 叫停会话循环，让 Run 立刻看到这条错误（否则它会一直等到连接出问题）
		onFatal()
	}
	for {
		n, err := t.dev.Read(buf)
		if err != nil {
			if ctx.Err() != nil {
				return // 外层取消：正常收尾，不当作故障上报
			}
			// 我们自己的 Close 是正常收尾（比如用户断开），不触发重连
			if errors.Is(err, ErrDeviceClosed) {
				return
			}
			report(err)
			return
		}
		if n <= 0 {
			continue
		}
		if n > proto.MaxPayload {
			t.log.Warn("网卡读到的包超过帧上限，已丢弃", "len", n, "max", proto.MaxPayload)
			continue
		}
		// 队列满时直接丢，先不复制。
		//
		// 拥塞时这个位置上每包都要 make 一次再扔掉。IP 层本就尽力而为，丢一个包
		// 让内层 TCP 重传，比在这里白分配好。len/cap 是近似值，下面仍留非阻塞
		// select 兜底并发变化。
		if len(t.pktCh) >= cap(t.pktCh) {
			t.Drops.UplinkBytes.Add(int64(n))
			if d := t.Drops.PktChFull.Add(1); d == 100 || d%1000 == 0 {
				t.log.Warn(fmt.Sprintf("上行拥塞，累计丢弃 %d 个包", d))
			}
			continue
		}
		pkt := make([]byte, n)
		copy(pkt, buf[:n])
		// 非阻塞投递：pktCh 满了宁可丢这个包，也不能把网卡读循环卡住。
		//
		// 阻塞的话，下游一旦慢下来（写超时、调度抖动、高流量积累），readPump 就停在
		// 这里不再读网卡 —— Wintun 的 ring 很快被内核填满，之后上行发包全部失败，
		// 表现就是「用着用着突然没网、断了重连才恢复」。IP 层本就尽力而为，丢一个包
		// 让内层 TCP 重传，比整条上行停摆好得多。
		select {
		case t.pktCh <- pkt:
		case <-ctx.Done():
			return
		default:
			// 丢一两个包是常态（调度抖动），持续丢才说明下游真的跟不上。
			// 阈值取 100：一次突发就能丢几十个，报到用户面前必须是「一直在丢」。
			t.Drops.UplinkBytes.Add(int64(n))
			if d := t.Drops.PktChFull.Add(1); d == 100 || d%1000 == 0 {
				t.log.Warn(fmt.Sprintf("上行拥塞，累计丢弃 %d 个包", d))
			}
		}
	}
}

// socketBufferBytes 是单条连接的收发缓冲目标值。
//
// 按跨境链路的带宽延迟积定的：100 Mbps × 200 ms RTT ≈ 2.5 MB。缓冲小于这个数，
// TCP 窗口就撑不满，吞吐会被 RTT 卡死 —— 表现是「带宽明明够，但单线程下载只有几 MB/s」。
// 取 4 MB 留一倍余量。
//
// 实际能不能调到由内核限制决定（Linux 受 net.core.rmem_max / wmem_max 约束，服务端
// 安装脚本已把它们提到 16 MB），调不上就按系统默认跑，不影响功能。
// socketBufferBytes 是显式设置的收发缓冲字节数，0 表示完全不设置。
//
// 默认 0（交给系统自动调节）：显式设 SO_RCVBUF/SO_SNDBUF 会关掉该 socket 的自动
// 调节（Linux 的 tcp_moderate_rcvbuf 对这条 socket 就失效了），而系统自动调节在
// 未知线路上通常比一个写死的数字更合适。之前固定 4 MB，等于把自动调节全关了。
//
// 想要 A/B 对照时用环境变量覆盖：ANTAPP_SOCKET_BUFFER=1048576 之类。
// 实测方法见 Codex 报告的 15 节：系统自动 vs 512K/1M/2M/4M，每次只改一项，
// 同时记录实际 socket 内存和窗口，不能只看请求值。
var socketBufferBytes = envSocketBufferBytes()

// 4 MB 这个值的来历（保留作参考，不再作为默认）：外层单条 TCP 实测峰值约 650 KB/s，
// RTT 275ms，BDP 约 180 KB；取 4 MB 留了 20 倍余量。
const socketBufferBytesReference = 4 << 20

func envSocketBufferBytes() int {
	v := strings.TrimSpace(os.Getenv("ANTAPP_SOCKET_BUFFER"))
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// tuneTCPBuffers 按配置调整这条 TCP 连接的收发缓冲。
//
// OpenVPN 用 --sndbuf / --rcvbuf 解决同一个问题：高延迟链路上内核默认缓冲装不下
// 在途数据，窗口打不满，吞吐上不去。Go 里对应 SetReadBuffer / SetWriteBuffer。
//
// 设置失败不当错误：不同平台对上限的处理不一致，调不上只是回到默认值。
func tuneTCPBuffers(conn net.Conn) {
	if socketBufferBytes <= 0 {
		return
	}
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		return
	}
	_ = tcp.SetReadBuffer(socketBufferBytes)
	_ = tcp.SetWriteBuffer(socketBufferBytes)
}

// session 建立一次完整会话并在其上搬运数据，返回是否成功握过手。
func (t *Tunnel) session(ctx context.Context) (bool, time.Duration, error) {
	if _, err := pki.ParseMode(string(t.inv.Mode)); err != nil {
		return false, 0, err
	}
	tlsCfg, err := pki.ClientTLSConfig(t.inv)
	if err != nil {
		return false, 0, err
	}

	// dial、TLS 握手、等 HELLO_ACK 三段共用一个总预算：三段各给 30 秒的话最坏会拖到 90 秒，
	// 而重连节奏（keepConnected 的 30 秒一轮）是按「一轮多久」安排的。
	// 不能只靠 defer cancel —— 下面要跑 sess.run 长循环，预算必须在它之前就释放。
	hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()

	dialer := &net.Dialer{}
	raw, err := dialer.DialContext(hctx, "tcp", t.inv.Server)
	if err != nil {
		return false, 0, fmt.Errorf("连接 %s: %w", t.inv.Server, err)
	}
	tuneTCPBuffers(raw)
	conn := tls.Client(raw, tlsCfg)
	defer closeOnDone(ctx, conn)()

	if err := conn.HandshakeContext(hctx); err != nil {
		raw.Close()
		return false, 0, fmt.Errorf("TLS 握手（证书或网络问题）: %w", err)
	}
	defer conn.Close()

	// 多连接并发数据面：sid 是本次逻辑会话的团队编号，成员连接靠它认亲。
	// members 请求来自连接码（0/1=单连接）；服务端在 ACK 里批准实际值。
	sid := newSessionID()
	// UDP 模式只要一条控制连接：数据包全走 UDP，成员连接没有意义
	wantMembers := effectiveMembers(t.inv.Members)
	mode := pki.ModeTCP
	if t.inv.UseUDP() {
		wantMembers = 1
		mode = pki.ModeUDP
	}

	hello, err := json.Marshal(map[string]any{
		"version": protoVersion, "client": t.inv.Name,
		"sid": sid, "members": wantMembers, "member": 0, "mode": mode,
	})
	if err != nil {
		return false, 0, err
	}
	if dl, ok := hctx.Deadline(); ok {
		_ = conn.SetWriteDeadline(dl)
	}
	if err := proto.WriteFrame(conn, proto.TypeHello, hello); err != nil {
		return false, 0, fmt.Errorf("发 HELLO: %w", err)
	}
	_ = conn.SetWriteDeadline(time.Time{})

	if dl, ok := hctx.Deadline(); ok {
		_ = conn.SetReadDeadline(dl)
	}
	typ, payload, err := proto.ReadFrame(conn)
	if err != nil {
		return false, 0, fmt.Errorf("等 HELLO_ACK: %w", err)
	}
	_ = conn.SetReadDeadline(time.Time{})
	if typ == proto.TypeBye {
		return false, 0, fmt.Errorf("服务端拒绝连接: %s", string(payload))
	}
	if typ != proto.TypeHelloAck {
		return false, 0, fmt.Errorf("期望 HELLO_ACK，收到 %s", typ.String())
	}

	var ack Ack
	if err := json.Unmarshal(payload, &ack); err != nil {
		return false, 0, fmt.Errorf("解析 HELLO_ACK: %w", err)
	}
	// 一条说完建连结果，且必须能在一行放得下（日志区一行约 73 个宽度单位，
	// 中文算两格）。所以只留服务端地址和并行数：
	//   - 隧道 IP 在状态栏左下角一直显示着，日志里重复一遍就会超宽被折开
	//   - gateway / mtu 由服务端配置决定，`antapp-linkd status` 更权威
	//   - sid 是 32 位 hex，用户看不懂
	connLine := fmt.Sprintf("已连接 %s", t.inv.Server)
	if ack.Members > 1 {
		connLine += fmt.Sprintf("（%d 条并行连接）", ack.Members)
	}
	t.log.Info(connLine)
	t.Stats.Connected.Store(true)
	defer t.Stats.Connected.Store(false)

	sess := newClientSession(t, conn, sid, tlsCfg, ack)
	defer sess.closeAll()
	sess.trace = t.Trace

	// UDP 模式：数据包改走 UDP。控制连接继续跑心跳与保活，并负责把本地 UDP 端口报给
	// 服务端（服务端按 TCP 远端 IP + 这个端口认人，不接受 UDP 包里自称的地址）。
	// UDP 模式只允许 UDP 承载业务数据；启动失败必须结束本次会话。
	if t.inv.UseUDP() {
		u, uerr := startUDPChannel(ctx, t.inv, conn.ConnectionState(), sess.dev, t.log, sess.stats,
			func(port int) error {
				var p [2]byte
				binary.BigEndian.PutUint16(p[:], uint16(port))
				return sess.write(proto.TypeUDPPort, p[:])
			})
		if uerr != nil {
			// UDP 模式就是要走 UDP：通道建不起来就明确失败，不偷偷退回 TCP。
			//
			// 退回 TCP 会把「UDP 端口没放行」伪装成「一切正常」—— 用户以为在用 UDP，
			// 实际跑的是 TCP，既违背「纯 UDP、不自动切换」的设计，也让故障无法定位。
			// 报错后连接失败，用户能直接看到「UDP 通道不可用」，自己决定放行端口，
			// 或换一张 TCP 连接码。
			//
			// 返回 false：通道没建起来就不算「连上过」。返回 true 会让 Run 把退避清零，
			// UDP 端口被封时变成每十几秒一次「握手 → 探测 5 秒 → 失败」的死循环。
			return false, 0, fmt.Errorf("UDP 数据通道不可用（%s 模式下数据只走 UDP，不回退 TCP）: %w",
				t.inv.Mode, uerr)
		}
		sess.udp = u
		// 让界面能查数据面状态；会话结束时清掉，别让下一个会话看到旧通道
		t.udpCh.Store(u)
		defer func() {
			t.udpCh.Store(nil)
			u.close()
		}()
		// 一条一行：加上 local_port 属性会超过日志区 75 格宽度，被截成省略号反而看不到端口
		t.log.Info(fmt.Sprintf("UDP 通道已启用（本地端口 %d）",
			u.conn.LocalAddr().(*net.UDPAddr).Port))
	}

	// 断线、退避、握手期间网卡照读不误，pktCh 里攒的是几秒到几分钟前的旧包：内层
	// TCP 早就重传过了，再发出去只会先把新会话的槽队列占满，让真正的新包被丢。
	if n := t.drainPending(); n > 0 {
		t.log.Debug("丢弃断线期间积压的上行包", "packets", n)
	}

	cancel() // 建连结束：后面的读循环与保活只受外层 ctx 约束
	connectedAt := time.Now()
	err = sess.run(ctx)
	return true, time.Since(connectedAt), err
}

// drainPending 非阻塞清空 pktCh，返回丢掉的包数。最多清一个队列深度：readPump
// 还在并发往里塞，不设上限的话洪峰时这里可能一直清不完。
func (t *Tunnel) drainPending() int {
	n := 0
	for n < cap(t.pktCh) {
		select {
		case <-t.pktCh:
			n++
		default:
			return n
		}
	}
	return n
}

// newSessionID 生成 16 字节随机数的 hex（32 字符），成员连接的认亲凭证。
func newSessionID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand 失败极罕见；退回时间戳保证唯一性足够
		return fmt.Sprintf("%032x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// effectiveMembers 把连接数归一到 1..maxMembers：连接码里 0/1=单连接，老服务端
// 不回 members 字段也是 0 —— 两种都必须退化成单连接，绝不能造出 0 长度槽表。
func effectiveMembers(n int) int {
	if n < 1 {
		return 1
	}
	if n > maxMembers {
		return maxMembers
	}
	return n
}

// newClientSession 组装一次逻辑会话：槽 0 恒为控制连接，成员槽从 1 开始。
// tlsCfg 是控制连接握手用的那份，成员连接必须复用它——各自新建会得到空会话缓存。
func newClientSession(t *Tunnel, conn net.Conn, sid string, tlsCfg *tls.Config, ack Ack) *clientSession {
	n := effectiveMembers(ack.Members)
	if t.inv.UseUDP() {
		// 服务端可能是老版本或没按 udp 模式回 ack，这里强制单连接：UDP 模式下建成员
		// 连接纯属浪费，而且数据本就不该再分到槽位上。
		n = 1
	}
	sess := &clientSession{
		tunnel: t, dev: t.dev, log: t.log, stats: &t.Stats,
		sid: sid, members: n, tlsCfg: tlsCfg, closed: make(chan struct{}),
		slots:    make([]net.Conn, n),
		writes:   make([]sync.Mutex, n),
		slotSeen: make([]atomic.Int64, n),
		flow:     proto.NewFlowTable(),
	}
	sess.slotTx = make([]chan slotBatch, n)
	for i := range sess.slotTx {
		sess.slotTx[i] = make(chan slotBatch, slotTxLen)
	}
	sess.slots[0] = conn
	t.activeSession.Store(sess)
	t.flow.Store(sess.flow)
	return sess
}

// slotTxLen 是每槽待写批的队列深度上限（批数）。
//
// pinode 日志里 16 批的槽队列几乎每个采样窗口都顶到 16，丢包都落在这一层；前一级
// 2048 包的 pktCh 从未满。64 批在测试服真实流量下仍会丢批，批数上限放到 256 吸收
// 微突发。批数不再单独决定排队深度 —— 真正限制积压的是下面的字节水位上限。
// 服务端下行槽队列 slotQueueLen 也同步到 256。
const slotTxLen = 256

// defaultSlotPendingBytes 是单槽「已入队但尚未写完」的字节水位上限（128 KiB）。
//
// 为什么不能只靠批数：每批上限 MaxBatchBytes=16KiB，256 批全满时是 4MiB，内层包在
// 队列里就超时死掉了。2026-12-28 在香港云服（RTT 185ms）用 2 路 curl 打满上行的实测：
//   - 关闭字节预算（纯 256 批）：ping 丢包 60%
//   - 512 KiB：丢包 6%，平均 RTT 721ms
//   - 128 KiB：丢包 0%，平均 RTT 356ms（基线 185ms）——128/192/256 KiB 三档对比中最优
// 批数上限 256 保留用于吸收小包微突发，字节水位负责在大包洪峰时不堆出秒级排队。
// 超出水位按 SlotQueueFull 丢批，内层 TCP 自己重传。
//
// 环境变量 ANTAPP_SLOT_PENDING_BYTES 可覆盖（0 表示关闭字节水位限制，仅按批数）。
var slotPendingBytesMax = envSlotPendingBytes()

func envSlotPendingBytes() int64 {
	const fallback int64 = 128 << 10
	v := strings.TrimSpace(os.Getenv("ANTAPP_SLOT_PENDING_BYTES"))
	if v == "" {
		return fallback
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return fallback
	}
	return n
}

// overPendingBudget 判断再塞入 size 字节后是否会突破字节水位上限。
// maxBytes <= 0 表示不限制字节，只看批数。
func overPendingBudget(curPending, size, maxBytes int64) bool {
	return maxBytes > 0 && curPending+size > maxBytes
}

// trimStaleToFloor 在字节水位被打满时，从队首丢弃积压最久的旧批次，把队列削到低位地板，
// 给刚进来的新批次让出位置。
//
// 为什么不沿用「满队直接丢新包」：
//   - 内层 TCP 发包端（Pi 区块同步）会一直按自己对链路速率的估算狂发；如果只丢最新包，
//     老包仍在队头慢慢发、新包不断被丢掉，队列会长时间钉在最高水位（实测 0.4.23 现场
//     slot_pending_bytes 连续 1 小时贴在 128KiB，隧道内 ping 涨到 600~1200ms）。
//   - 从队首挤出旧包把队列削到 floor（预算的 1/4 ≈ 32KiB），新包进入的是已经腾空的队列，
//     平均排队时延从 ~0.6s 降到 ~0.15s；内层各条 TCP 流更早感知拥塞、收敛拥塞窗口。
//   - 微突发未超 maxBytes 时不触发，一个包都不丢。
//
// 返回本次丢弃的批数与总字节数，由调用方统一记账（不在这里逐批 add 计数器）。
// 调用方必须持有 s.queueMu：入队侧在锁内摘队列不会与入队并发，channel 的每次取出
// 只会被一个接收者拿到，因此也不会和正在读 channel 的写协程抢同一批数据。
func trimStaleToFloor(q chan slotBatch, pending *atomic.Int64, size, maxBytes int64) (dropped int, droppedBytes int64) {
	if maxBytes <= 0 {
		return 0, 0
	}
	floor := maxBytes / 4
	// 关键：一直挤到「剩余存量 + 本次新包 <= 地板」为止。
	// 若只挤到「不超 maxBytes」就停，队列下次只多一个包又会立刻触顶，永远贴着满水位。
	// 若单批 size 本身就大于 floor（极端大单批），会把队列挤到空（len==0）退出；
	// 此时只要 size 不超过完整预算 maxBytes，外层仍允许它进空队列发送。
	for pending.Load()+size > floor {
		select {
		case old := <-q:
			n := int64(len(old.data))
			pending.Add(-n)
			dropped++
			droppedBytes += n
		default:
			return dropped, droppedBytes
		}
	}
	return dropped, droppedBytes
}

// enqueue 把一批上行投递给槽 k 的写协程，立即返回。
//
// 批缓冲由 pumpFromDevice 复用，投递后马上会被覆盖，所以必须在这里拷一份。
// 队列满就丢这批：内层 TCP 会重传，比让网卡 reader 停下来等某一槽好得多。
func (s *clientSession) enqueue(k int, batch []byte) {
	_, conn, _ := s.writeSlotData(k)
	s.enqueueOn(k, conn, batch)
}

func (s *clientSession) discardStaleBatch(n int) {
	if n > 0 {
		s.tunnel.Drops.StaleBatch.Add(1)
		s.tunnel.Drops.UplinkBytes.Add(int64(n))
	}
}

func (s *clientSession) discardQueuedBatches(k int) {
	if k < 0 || k >= len(s.slotTx) {
		return
	}
	for {
		select {
		case batch := <-s.slotTx[k]:
			s.slotPendingBytes[k].Add(-int64(len(batch.data)))
			s.discardStaleBatch(len(batch.data))
		default:
			return
		}
	}
}

func (s *clientSession) enqueueOn(k int, conn net.Conn, batch []byte) {
	if len(batch) == 0 {
		return
	}
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.isClosed() {
		s.discardStaleBatch(len(batch))
		return
	}
	if k < 0 || k >= len(s.slotTx) {
		s.tunnel.Drops.EmptySlot.Add(1)
		s.tunnel.Drops.UplinkBytes.Add(int64(len(batch)))
		return
	}
	// 批数硬上限满了直接丢本批、不做拷贝，保证拥塞路径零分配（有专门的测试钉住）。
	if len(s.slotTx[k]) >= cap(s.slotTx[k]) {
		s.tunnel.recordSlotDepth(k, len(s.slotTx[k]))
		s.tunnel.Drops.SlotQueueFull.Add(1)
		s.slotQueueDrops[k].Add(1)
		s.tunnel.Drops.UplinkBytes.Add(int64(len(batch)))
		return
	}
	// 字节水位超限时：从队首挤出旧包把队列削到低位地板（预算 1/4），让新包排在短队列后面。
	// 被挤掉的批按「队列满」记账（和直接丢新包同属拥塞丢弃口径），drop_stale 仍只表示会话收尾丢弃。
	if overPendingBudget(s.slotPendingBytes[k].Load(), int64(len(batch)), slotPendingBytesMax) {
		trimDropped, trimBytes := trimStaleToFloor(s.slotTx[k], &s.slotPendingBytes[k], int64(len(batch)), slotPendingBytesMax)
		if trimDropped > 0 {
			s.tunnel.Drops.SlotQueueFull.Add(int64(trimDropped))
			s.slotQueueDrops[k].Add(int64(trimDropped))
			s.tunnel.Drops.UplinkBytes.Add(trimBytes)
		}
		// 削到地板后仍放不下本批（仅可能出现在单批 size 异常大于地板上限时）：丢本批，不拷贝。
		if overPendingBudget(s.slotPendingBytes[k].Load(), int64(len(batch)), slotPendingBytesMax) {
			s.tunnel.recordSlotDepth(k, len(s.slotTx[k]))
			s.tunnel.Drops.SlotQueueFull.Add(1)
			s.slotQueueDrops[k].Add(1)
			s.tunnel.Drops.UplinkBytes.Add(int64(len(batch)))
			return
		}
	}
	// 批缓冲由 pumpFromDevice 复用，投递后马上会被覆盖，所以必须在这里拷一份。
	cp := make([]byte, len(batch))
	copy(cp, batch)
	s.slotPendingBytes[k].Add(int64(len(cp)))
	select {
	case s.slotTx[k] <- slotBatch{data: cp, conn: conn}:
		s.tunnel.recordSlotDepth(k, len(s.slotTx[k]))
		s.stats.TxQueued.Add(uint64(len(cp)))
	default:
		s.slotPendingBytes[k].Add(-int64(len(cp)))
		s.tunnel.recordSlotDepth(k, len(s.slotTx[k]))
		s.tunnel.Drops.UplinkBytes.Add(int64(len(batch)))
		s.slotQueueDrops[k].Add(1)
		// 只计数，不逐条记录：拥塞时每批都会触发，写日志会刷屏；「丢包统计」
		// 那行按原因汇总了同样的数字。
		s.tunnel.Drops.SlotQueueFull.Add(1)
	}
}

// slotWriteLoop 消费槽 k 的上行批，每个槽一条协程，互不阻塞。
//
// flushBatch 只在写控制连接失败或会话该结束时返回错误；成员槽写失败它会自己摘槽
// 并返回 nil。所以拿到错误就意味着该结束会话，投给 errCh 让 run 走重连。
func (s *clientSession) slotWriteLoop(ctx context.Context, k int, errCh chan<- error) {
	for {
		select {
		case <-ctx.Done():
			s.discardQueuedBatches(k)
			return
		case batch := <-s.slotTx[k]:
			if ctx.Err() != nil {
				s.slotPendingBytes[k].Add(-int64(len(batch.data)))
				s.discardStaleBatch(len(batch.data))
				s.discardQueuedBatches(k)
				return
			}
			err := flushBatchOn(ctx, s, k, batch.conn, batch.data)
			s.slotPendingBytes[k].Add(-int64(len(batch.data)))
			if err != nil {
				// 会话已在收尾时 errCh 可能没人收，用非阻塞投递免得协程卡死
				select {
				case errCh <- err:
				default:
				}
				return
			}
		}
	}
}

// slotBatch 的连接身份在选槽时固定，成员补拨不能接管旧批次。
type slotBatch struct {
	data []byte
	conn net.Conn
}

type clientSession struct {
	tunnel *Tunnel
	dev    Device
	log    *slog.Logger
	stats  *Stats
	// recycleDeferrals 是本次会话因「正在传输」推迟重建的次数。只被 recycleAt
	// 那条协程写，日志和诊断读。
	recycleDeferrals int
	// ctrlSeen 只由控制连接（槽 0）的收帧刷新。判死必须看会话命脉那一条连接：
	// 成员连接的下行数据不刷新它，否则控制连接单向半开时，只要成员槽还有流量
	// 就永远不判死，哈希到槽 0 的内层流全部黑洞。
	ctrlSeen atomic.Int64

	// slotSeen 记每槽最近一次收到任何帧的时间（UnixNano，0 = 还没收到过）。
	//
	// 成员连接以前只有写超时能摘槽：下行单向死掉时上行写照样成功（数据进了本机
	// 发送缓冲），槽位一直"活着"继续接流，而分到它的流全部黑洞 —— 这时控制连接
	// 心跳正常、面板显示已连接，用户只会觉得"突然没网"，日志里一条线索都没有。
	// memberHeartbeat 靠这个时间戳判活，watchRunStats 把它写进日志。
	slotSeen []atomic.Int64

	sid     string // 逻辑会话 ID
	members int    // 生效连接数（含控制连接）
	tlsCfg  *tls.Config
	trace   *OrderTracer    // 联调顺序追踪（nil = 关闭）
	ctx     context.Context // 会话上下文（run 里赋值），收尾时用来判断写失败是否预期内

	// closed 是本会话的关闭信号：run 返回后由 closeAll 关闭，让还阻塞在设备读上、
	// 或正要往旧连接写包的 goroutine 能自己退出。设备跨会话复用、不能靠关设备来收尾。
	closed    chan struct{}
	closeOnce sync.Once
	queueMu   sync.Mutex // 串行化批次入队与会话关闭时的队列清理

	mu     sync.Mutex
	slots  []net.Conn   // slots[0]=控制连接；成员槽位从 1 开始，nil=空
	writes []sync.Mutex // 每槽一把写锁；成员槽空时流量落回控制连接，锁也跟着落回

	// slotTx 是每槽的上行待写队列，由各自独立的写协程消费。
	//
	// 以前上行只有一个 pumpFromDevice 顺序 flushBatch：任意一条成员连接卡在重传上
	// （单次写超时 20 秒），其他健康成员的上行也发不出去，64 个包的 pktCh 随即填满
	// 开始丢包。服务端早就是每槽独立 writer（sc.writeLoop），客户端一直缺这一层。
	slotTx           []chan slotBatch
	slotPendingBytes [maxMembers]atomic.Int64
	slotQueueDrops   [maxMembers]atomic.Int64

	// flow 决定上行包走哪个槽：已有流固定不变（保序），新流优先进入排队字节较少的槽。
	// 纯哈希做不到均衡，一条大流会把某条成员连接塞到写超时被摘掉。
	flow *proto.FlowTable

	// udp 是 UDP 数据通道（mode=udp 且启动成功时才有）。非 nil 时上行数据不走槽位。
	udp *udpChannel
}

func (s *clientSession) flowSlot(packet []byte) int {
	var pendingBytes [maxMembers]int64
	for k := 1; k < s.members && k < len(s.slotTx); k++ {
		pendingBytes[k] = s.slotPendingBytes[k].Load()
		// 满队列即使批次很小，也不能成为新流的低压候选。
		if len(s.slotTx[k]) >= cap(s.slotTx[k]) {
			pendingBytes[k] = math.MaxInt64
		}
	}
	return s.flow.SlotWithPressure(packet, s.members, s.slotAlive, pendingBytes[:s.members])
}

// sessionEnded 报告会话是否已进入收尾（此时连接会随会话一起关，写失败是预期内的）。
func (s *clientSession) sessionEnded() bool {
	return s.ctx != nil && s.ctx.Err() != nil
}

// closeAll 关掉会话的全部连接，把阻塞在 ReadFrame 上的读循环放出来。
//
// 槽 0 只关不清空：writeSlot/slot 在槽 0 为 nil 时返回的是 nil 接口，随后的
// SetWriteDeadline 或 ReadFrame 会 panic；留一个已关闭的连接，读写一样立刻失败。
func (s *clientSession) closeAll() {
	s.closeOnce.Do(func() {
		s.queueMu.Lock()
		close(s.closed)
		for k := range s.slotTx {
			s.discardQueuedBatches(k)
		}
		s.queueMu.Unlock()
		// 会话结束后把采样值清零，避免下一次报告读到上一会话的深度。
		if s.tunnel.activeSession.CompareAndSwap(s, nil) {
			for k := range s.tunnel.slotDepth {
				s.tunnel.slotDepth[k].Store(0)
			}
		}
		s.tunnel.flow.CompareAndSwap(s.flow, nil)

		s.mu.Lock()
		members := make([]net.Conn, 0, len(s.slots))
		for i := 1; i < len(s.slots); i++ {
			if s.slots[i] != nil {
				members = append(members, s.slots[i])
				s.slots[i] = nil
			}
		}
		ctrl := s.slots[0]
		s.mu.Unlock()

		// 关闭放在锁外：Close 可能阻塞，不能压着槽表
		for _, c := range members {
			_ = c.Close()
		}
		if ctrl != nil {
			_ = ctrl.Close()
		}
	})
}

// isClosed 报告会话是否已收尾。
func (s *clientSession) isClosed() bool {
	select {
	case <-s.closed:
		return true
	default:
		return false
	}
}

// slotWriteTimeout 限制单次写连接。卡住的连接必须能摘掉，否则会拖停整条分发链路。
//
// 10 秒：原来是 20 秒，但用户实测「打开 Pi App 转圈几十秒才突然恢复」—— 一条
// 卡在重传上的成员能把那条流堵满整个写超时窗口，而 20 秒对浏览器来说等于卡死。
// 缩到 10 秒足够盖住链路丢包时 TCP 的重传节奏（1s/2s/4s 三次重试），又不会让
// 用户对着转圈等半分钟。
//
// 不能再缩：上行很满、链路实测有 30% 级别丢包时，5 秒不够把一批写完，成员连接
// 会被反复误杀（这条是之前实测得出的，5 秒不可取）。
const slotWriteTimeout = 10 * time.Second

// writeSlot 返回实际承载的连接、它的写锁与实际槽号。锁必须跟着落回控制连接，
// 否则会和心跳的两次 Write 交错把帧撕开；实际槽号用来区分写不动的是成员还是会话命脉。
func (s *clientSession) writeSlot(k int) (int, net.Conn, *sync.Mutex) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if k <= 0 || k >= len(s.slots) || s.slots[k] == nil {
		return 0, s.slots[0], &s.writes[0]
	}
	return k, s.slots[k], &s.writes[k]
}

// writeSlotData 与 writeSlot 一样取槽，但空槽返回 nil 而不落回控制连接。
// 数据批必须走这条：成员断一条，本该发它的包若灌进跑心跳的槽 0，PING/PONG 就要排队，
// 面板延迟立刻从两百毫秒涨到上千（服务端那份 flushBatch 踩过同一个坑）。
// k == 0 仍然合法 —— 单连接模式下所有流量本来就在控制连接上。
func (s *clientSession) writeSlotData(k int) (int, net.Conn, *sync.Mutex) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if k < 0 || k >= len(s.slots) || s.slots[k] == nil {
		return 0, nil, nil
	}
	return k, s.slots[k], &s.writes[k]
}

// slotAlive 报告槽位 k 此刻是否有连接。FlowTable 靠它避开空槽 —— 分给空槽的新流下行
// 会被 flushBatch 整批丢掉，那条流就再也不通了，而且流表不会自我纠正。
func (s *clientSession) slotAlive(k int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return k > 0 && k < len(s.slots) && s.slots[k] != nil
}

// write 串行化对控制连接的写：搬包和心跳来自不同 goroutine。
func (s *clientSession) write(t proto.Type, payload []byte) error {
	_, conn, mu := s.writeSlot(0)
	mu.Lock()
	defer mu.Unlock()
	if err := conn.SetWriteDeadline(time.Now().Add(slotWriteTimeout)); err != nil {
		return err
	}
	return proto.WriteFrame(conn, t, payload)
}

// pingMember 往指定成员槽写一个心跳帧保活。
//
// 持该槽的写锁：同一条连接上还有数据批在写（flushBatch），裸写会把帧撕开。
func (s *clientSession) pingMember(k int) error {
	actual, conn, mu := s.writeSlot(k)
	if actual != k {
		// 槽已空，流量落回控制连接，没什么可保活的
		return nil
	}
	mu.Lock()
	defer mu.Unlock()
	if err := conn.SetWriteDeadline(time.Now().Add(slotWriteTimeout)); err != nil {
		return err
	}
	ts := make([]byte, 8)
	binary.BigEndian.PutUint64(ts, uint64(time.Now().UnixNano()))
	return proto.WriteFrame(conn, proto.TypePing, ts)
}

// memberHeartbeat 给一条成员连接保活，直到会话结束、这条连接写不动，或它的槽位
// 已经被摘掉/换掉。
//
// 服务端会回 PONG（老服务端会忽略，但上行有包就已经能刷新 NAT 映射了）。
func (s *clientSession) memberHeartbeat(ctx context.Context, k int, conn net.Conn) {
	ticker := time.NewTicker(memberPingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.closed:
			return
		case <-ticker.C:
			// 槽位已经不是自己了（被摘除、或维护协程换了新连接）：退出。
			// 不检查的话这条协程会一直空转到会话结束 —— pingMember 在空槽上返回
			// nil，循环因此永不退出，反复掉线就积累一堆死心跳。
			if s.slotConn(k) != conn {
				return
			}
			// 下行判活：心跳发出去了不代表对方回了。上行还通、下行已死时写永远
			// 成功，这条槽会一直看起来"活着"，被分到它的流全部黑洞。只对收到过
			// 帧的连接判（老服务端不回 PONG，不能误杀）。
			if seen := s.slotSeen[k].Load(); seen != 0 {
				if idle := time.Since(time.Unix(0, seen)); idle > memberDeadAfter {
					s.log.Warn(fmt.Sprintf("成员连接下行 %s 无回音，摘除重拨（成员 %d）",
						idle.Round(time.Second), k))
					s.dropSlot(k, conn)
					return
				}
			}
			if err := s.pingMember(k); err != nil {
				// 单向写故障未必能唤醒 Read，必须主动关连接才能让维护协程补拨。
				s.dropSlot(k, conn)
				if ctx.Err() != nil || s.isClosed() {
					return
				}
				n := s.tunnel.Drops.MemberDrop.Add(1)
				s.log.Warn("成员连接心跳写失败，已摘除", "member", k,
					"reason", connBrokenReason(err), "drops", n)
				return
			}
		}
	}
}

var (
	// memberPingInterval 是成员连接的心跳间隔。
	//
	// 成员连接上只有数据帧、没有控制帧：流量稀疏时它会长时间没有包往返，
	// 跨境链路的 NAT 会把这种连接的状态清掉，客户端随后读到 i/o timeout、
	// 摘槽重拨（实测 3 条数据连接时每 1~2 分钟一次）。定期发一个小帧保活，
	// 比事后重拨便宜得多。取 15s 是为了短于常见 NAT 超时（30s 起）。
	//
	// 是 var 而不是 const 只为让测试能临时调小它；生产路径没人写它。
	memberPingInterval = 15 * time.Second

	// memberDeadAfter 是成员连接「下行多久没回音就判死」的阈值。
	//
	// 取 3 个心跳周期：服务端每收到一个 PING 就回一个 PONG，正常情况下这个时间戳
	// 每 15 秒刷新一次；45 秒没刷新说明连续两个 PONG 都没回来，不是抖动。
	//
	// 必须显著小于服务端的 memberIdleTimeout（120 秒）：那边判的是「上行没数据」，
	// 这边判的是「下行没回包」，两个方向都可能单独死掉。
	//
	// 只在收到过至少一帧之后才启用（见 memberHeartbeat）：老服务端不回 PONG，
	// 加这个判据之前没人验证过这一点，不能把兼容版本误杀成死连接。
	memberDeadAfter = 45 * time.Second
)

// touchSlot 记录「这条连接」刚收到一帧，返回它是否仍拥有该槽。
//
// 必须校验连接身份：旧读循环可能在摘槽之后才恢复执行（ReadFrame 已经返回、
// 调度器把它挂起，心跳摘槽、新连接入槽后才轮到它），不校验就会把旧连接的
// 收帧时间写到新连接上，让新连接的下行判死被推迟。
func (s *clientSession) touchSlot(k int, conn net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if k < 0 || k >= len(s.slots) || s.slots[k] != conn {
		return false
	}
	s.slotSeen[k].Store(time.Now().UnixNano())
	return true
}

// slotConn 返回槽位 k 上此刻的连接；空槽或越界返回 nil（不像 slot 那样兜底到控制连接）。
func (s *clientSession) slotConn(k int) net.Conn {
	s.mu.Lock()
	defer s.mu.Unlock()
	if k < 0 || k >= len(s.slots) {
		return nil
	}
	return s.slots[k]
}

// attachSlot 把新连接放进槽位 k，并把判活时间重置为现在。
//
// 时间必须重置：槽位是复用的，上一条连接留下的 slotSeen 会被 memberHeartbeat
// 当成新连接的静默时长；而判活排在发 PING 之前，旧值超过阈值就会在第一个周期
// 直接摘掉刚补上来的连接 —— PONG 都没机会回来，形成「拨通→15 秒→掉」的循环。
func (s *clientSession) attachSlot(k int, conn net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if k < 0 || k >= len(s.slots) || s.slots[k] != nil {
		return false
	}
	s.slots[k] = conn
	// 和入槽放在同一个临界区：新连接的判活基线必须从这条连接开始算，
	// 不能沿用上一条连接留下的时间。这里直接写，不能调用会再次加锁的 touchSlot。
	s.slotSeen[k].Store(time.Now().UnixNano())
	return true
}

// slot 返回槽位 k 的连接；越界或空槽 → 控制连接兜底。
func (s *clientSession) slot(k int) net.Conn {
	s.mu.Lock()
	defer s.mu.Unlock()
	if k < 0 || k >= len(s.slots) || s.slots[k] == nil {
		return s.slots[0]
	}
	return s.slots[k]
}

// closeOnDone 在 ctx 结束时关闭 conn，把阻塞在 ReadFrame 上的读循环放出来；
// 返回的 stop 供会话正常结束时收掉监听协程。
func closeOnDone(ctx context.Context, conn io.Closer) (stop func()) {
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()
	return func() { close(done) }
}

// dialMember 拨一条成员连接并完成认亲握手；成功后进入该连接的读循环（阻塞）。
// TLS 配置复用会话里那一份：会话缓存在成员连接之间共享，才有机会走会话恢复。
//
// 返回值里的时长是这条连接在槽里待了多久（没入槽就是 0）。读循环只会以错误结束，
// 所以光看 err 分不清「根本没建起来」和「用了几小时才断」，补拨的退避要靠这个数区分。
func (t *Tunnel) dialMember(ctx context.Context, sess *clientSession, k int) (time.Duration, error) {
	// 建连这三段共用一个总预算（见 memberHandshakeTimeout）。进入读循环前必须让它失效，
	// 并且保活与关闭只认外层 ctx —— 否则预算一到，会把一条已经正常工作的成员连接关掉。
	hctx, cancelBudget := context.WithTimeout(ctx, memberHandshakeTimeout)
	defer cancelBudget() // 兜底：任何提前 return 都要把预算放掉

	dialer := &net.Dialer{}
	raw, err := dialer.DialContext(hctx, "tcp", t.inv.Server)
	if err != nil {
		return 0, fmt.Errorf("成员连接 %d 拨号: %w", k, err)
	}
	tuneTCPBuffers(raw)
	conn := tls.Client(raw, sess.tlsCfg)
	// 握手失败、被拒、读循环退出、ctx 结束都收口到这一处：不关连接就会漏 fd，
	// 读循环也会永远卡在 ReadFrame 上
	defer conn.Close()
	defer closeOnDone(ctx, conn)()

	if err := conn.HandshakeContext(hctx); err != nil {
		return 0, fmt.Errorf("成员连接 %d TLS 握手: %w", k, err)
	}
	if conn.ConnectionState().DidResume {
		// 每次补拨都有，日常日志里纯噪声；验收会话恢复时开 Debug 看
		t.log.Debug("成员连接复用了 TLS 会话", "member", k, "did_resume", true)
	}

	hello, _ := json.Marshal(map[string]any{
		"version": protoVersion, "client": t.inv.Name,
		"sid": sess.sid, "members": sess.members, "member": k,
	})
	// HELLO 的写也要吃总预算：高丢包/零窗口下 write 能长时间阻塞，而 hctx 到期并不会
	// 关掉连接（closeOnDone 监听的是外层 ctx），只靠它封不住这一段。
	if dl, ok := hctx.Deadline(); ok {
		_ = conn.SetWriteDeadline(dl)
	}
	if err := proto.WriteFrame(conn, proto.TypeHello, hello); err != nil {
		return 0, err
	}
	_ = conn.SetWriteDeadline(time.Time{})
	// 等两个 ACK 也吃同一个总预算：用 hctx 的截止时刻，而不是再起一段独立超时
	if dl, ok := hctx.Deadline(); ok {
		_ = conn.SetReadDeadline(dl)
	}
	typ, _, err := proto.ReadFrame(conn)
	if err != nil {
		return 0, err
	}
	if typ == proto.TypeBye {
		return 0, fmt.Errorf("成员连接 %d 被服务端拒绝: %s", k, "见服务端日志")
	}
	if typ != proto.TypeMemberAck {
		return 0, fmt.Errorf("成员连接 %d 期望 MEMBER_ACK 收到 %s", k, typ.String())
	}
	// 第一个 ACK 收到：加入被接受。继续等第二个 ACK（带槽位号）=
	// 服务端读循环已启动的信号，收到它才把连接当可用
	typ2, _, err := proto.ReadFrame(conn)
	if err != nil {
		return 0, err
	}
	_ = conn.SetReadDeadline(time.Time{})
	// 建连结束：立刻把预算放掉，后面的读循环与保活只受外层 ctx 约束
	cancelBudget()
	if typ2 != proto.TypeMemberAck {
		return 0, fmt.Errorf("成员连接 %d 期望就绪 ACK 收到 %s", k, typ2.String())
	}

	if !sess.attachSlot(k, conn) {
		return 0, fmt.Errorf("成员连接 %d 槽位不可用", k)
	}
	joinedAt := time.Now()
	// 逐条报「就位」而不是只在凑齐时报一条：哪一条卡住了、补了几次才上来，
	// 都要能一眼看出来。现在日志区是单行模式，一条一行不会挤。
	t.log.Info(fmt.Sprintf("连接已就位 %d/%d", sess.liveCount(), sess.members))

	// 这条连接要自己保活（理由见 memberPingInterval）：会话收尾或写不动时退出
	heartbeatCtx, stopHeartbeat := context.WithCancel(ctx)
	heartbeatDone := make(chan struct{})
	go func() { defer close(heartbeatDone); sess.memberHeartbeat(heartbeatCtx, k, conn) }()
	defer func() { stopHeartbeat(); _ = conn.Close(); <-heartbeatDone }()

	// 读循环：成员连接上来的包写网卡；断开摘槽（该槽流量落回控制连接）
	for {
		typ, payload, err := proto.ReadFrame(conn)
		if err != nil {
			sess.mu.Lock()
			if sess.slots[k] == conn {
				sess.slots[k] = nil
			}
			sess.mu.Unlock()
			reason := connBrokenReason(err)
			if reason == "本端关闭" {
				// dropSlot 主动摘掉的连接：写那侧已经 Warn 过，这里只留 Debug，
				// 否则同一件事会打两条（一条信息一条警告），读起来像两个故障。
				t.log.Debug("成员连接已摘除", "member", k)
			} else {
				n := sess.tunnel.Drops.MemberDrop.Add(1)
				t.log.Warn("成员连接断开", "member", k, "reason", reason,
					"drops", n, "live", sess.liveCount())
			}
			return time.Since(joinedAt), err
		}
		// 任何帧都算「这条连接的下行还活着」：PONG 证明心跳被应答，IP 帧证明业务
		// 下行还在动。memberHeartbeat 靠它判死。
		//
		// 这里顺带校验槽位归属：槽位可能已经被新连接接管（旧连接被心跳摘除后
		// 补拨上来），这条是旧读循环的迟到帧 —— 不能再刷新新连接的判活时间，
		// 也不能把过期 IP 包提交给网卡。
		if !sess.touchSlot(k, conn) {
			return time.Since(joinedAt), fmt.Errorf("成员连接 %d 已不在槽位上", k)
		}
		switch typ {
		case proto.TypeIP:
			if t.inv.UseUDP() || sess.udp != nil {
				sess.dropSlot(k, conn)
				return time.Since(joinedAt), fmt.Errorf("UDP 模式拒收 TCP 成员连接上的业务数据")
			}
			sess.trace.Record("rx", k, payload)
			if _, err := sess.dev.Write(payload); err != nil {
				// 这条读循环马上要退出，槽位必须跟着摘掉：留着的话分发仍会哈希到它，
				// 包只会写进这条再没人读的连接（和上面读错误路径同一个理由）。
				sess.mu.Lock()
				if sess.slots[k] == conn {
					sess.slots[k] = nil
				}
				sess.mu.Unlock()
				return time.Since(joinedAt), err
			}
			sess.stats.RxBytes.Add(uint64(len(payload)))
		case proto.TypeBye:
			// 服务端拒绝了这条成员连接，或正在关它：立刻摘槽，别继续往里写
			sess.mu.Lock()
			if sess.slots[k] == conn {
				sess.slots[k] = nil
			}
			sess.mu.Unlock()
			t.log.Warn("成员连接被服务端关闭", "member", k, "reason", string(payload))
			return time.Since(joinedAt), fmt.Errorf("成员连接 %d 被服务端关闭: %s", k, string(payload))
		case proto.TypePong:
			// 心跳得到应答，说明这条连接还活着；不需要别的动作
		default:
			// 成员连接只搬数据，其他帧忽略
		}
	}
}

// memberStagger 是成员连接首次拨号之间的间隔。
//
// 刻意不并发建：几条 TLS 在几十毫秒内挤向同一个 IP:端口是很好认的行为特征，
// 正常客户端不会这样。错开也不影响可用性 —— 成员没就位时数据走控制连接。
const memberStagger = 400 * time.Millisecond

// memberStableAfter 是成员连接「算是稳定用过」的门槛：在槽里待够这么久才断开，
// 补拨时退避清零；不到这个数就断的（刚入槽就被掐）仍按失败退避，免得一条反复
// 闪断的连接让补拨变成一秒几次的 TLS 握手风暴。
const memberStableAfter = 30 * time.Second

// memberDial 是 maintainMembers 拨成员连接的入口。用 var 只为测试能换成桩。
var memberDial = func(ctx context.Context, t *Tunnel, sess *clientSession, k int) (time.Duration, error) {
	return t.dialMember(ctx, sess, k)
}

// memberRetryDelay 是补拨成员连接前的等待。
//
// 首次（含断开后的第一次补拨）不等待：单条成员连接断掉时数据还能走其他槽，越快补回
// 越好 —— 让它干等十秒没有任何好处，只会让多连接长时间退化成少连接、吞吐直接掉。
// 只有连续失败才退避，而且用比会话级重连短得多的档位（1s 起、封顶 15s）：这里退避的
// 代价是吞吐，不像整条隧道断开那样需要给对端留恢复时间。
func memberRetryDelay(attempt int) time.Duration {
	if attempt <= 0 {
		return 0
	}
	if attempt > 5 {
		attempt = 5
	}
	d := time.Second << (attempt - 1) // 1s 2s 4s 8s 16s
	if d > 15*time.Second {
		return 15 * time.Second
	}
	return d
}

// maintainMembers 每个成员槽位一条常驻协程：退避重拨，断开后自动补位。
// JOIN 失败绝不结束会话——最坏情况所有流量都走控制连接。
func maintainMembers(ctx context.Context, t *Tunnel, sess *clientSession) {
	var wg sync.WaitGroup
	for k := 1; k < sess.members; k++ {
		k := k
		wg.Add(1)
		go func() {
			defer wg.Done()
			// 只在首次建连时错开；断开后的补拨走退避 —— 那是恢复路径，不快不行。
			if k > 1 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(memberStagger * time.Duration(k-1)):
				}
			}
			attempt := 0
			for {
				// 首次与断开后的第一次补拨都不等待（memberRetryDelay(0) == 0）；
				// 只有连续失败才退避。
				if d := memberRetryDelay(attempt); d > 0 {
					select {
					case <-ctx.Done():
						return
					case <-time.After(d):
					}
				} else if ctx.Err() != nil {
					return
				}
				up, err := memberDial(ctx, t, sess, k)
				if ctx.Err() != nil {
					return
				}
				if up >= memberStableAfter {
					// 稳定用过一阵才断开：这是正常补位，不是建连失败。原来这里也会让
					// attempt 加一，一个 12 小时的会话里断上几次，之后每次补拨都要白等
					// 15 秒，还会误报「成员补不上」。
					attempt = 0
					continue
				}
				if err != nil {
					// 前几次留 Debug：刚建连时成员还在建，失败一两次是正常的。
					// 但持续补不上就必须 Warn —— 那种状态下控制连接还活着、面板显示
					// 「已连接」，而上行数据全被 emptySlotDrops 丢掉，用户只觉得
					// 「突然没网」，日志里却一条线索都没有。
					if attempt < 3 {
						t.log.Debug("成员连接补拨失败", connLogAttrs(err, nil,
							"member", k, "retry_in", memberRetryDelay(attempt+1))...)
					} else if attempt == 3 || attempt%10 == 0 {
						t.log.Warn(fmt.Sprintf("成员补不上，上行在丢（成员 %d，已试 %d 次，连接 %d/%d）",
							k, attempt+1, sess.liveCount(), sess.members))
					}
				}
				if attempt < 10 {
					attempt++
				}
			}
		}()
	}
	wg.Wait()
}

// liveCount 报告当前存活连接数（日志用）。
func (s *clientSession) liveCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.slots {
		if c != nil {
			n++
		}
	}
	return n
}

func (s *clientSession) run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	start := func(fn func()) { workers.Add(1); go func() { defer workers.Done(); fn() }() }
	defer func() { cancel(); s.closeAll(); workers.Wait() }()
	s.ctx = ctx
	s.touchCtrl()
	errCh := make(chan error, 4)
	report := func(err error) {
		select {
		case errCh <- err:
		case <-ctx.Done():
		}
	}
	for k := 0; k < s.members && k < len(s.slotTx); k++ {
		start(func() { s.slotWriteLoop(ctx, k, errCh) })
	}
	start(func() { report(s.pumpFromTunnel(ctx)) })
	start(func() { report(s.pumpFromDevice(ctx)) })
	start(func() { report(s.heartbeat(ctx)) })
	start(func() { s.watchDataPath(ctx) })
	start(func() { s.watchUDP(ctx, errCh) })
	start(func() {
		if err := s.recycleAt(ctx); err != nil {
			report(err)
		}
	})
	if s.members > 1 {
		start(func() { maintainMembers(ctx, s.tunnel, s) })
	}
	select {
	case <-ctx.Done():
		return nil
	case err := <-errCh:
		return err
	}
}

// touchCtrl 记下控制连接最近一次收到帧的时间（心跳判死的唯一依据）。
func (s *clientSession) touchCtrl() { s.ctrlSeen.Store(time.Now().UnixNano()) }

// errScheduledRecycle 是「到点主动重建会话」的哨兵错误。
//
// 它走上层 Run 的普通重连路径（退避、重建 TLS、重新 JOIN），所以不需要任何额外的
// 重连逻辑 —— 只要让会话返回它，现有循环就会把连接重开一次。
var errScheduledRecycle = errors.New("定期重建连接")

// 自动重建会话的阈值。用 var 而不是 const：测试要把周期压到毫秒级。
var (
	// recycleEvery 是自动重建会话的周期。默认 48 小时开启；验证期可以用
	// ANTAPP_RECYCLE=0 关闭、或用别的时间覆盖（见 envRecycleEvery）。
	//
	// 历史：链路做了 ECMP，同一条 TCP 流的包固定哈希到某条物理路径上。一旦那条路径
	// 乱序严重（实测 rcv_ooopack 到过 20 万、乱序率 20%+），这条连接在整个生命周期
	// 里都换不出去 —— 表现为「连上了但什么都打不开，重启云服或点重连立刻恢复」。
	// 重连会换一个源端口，等于重新抽签选路径，这是客户端唯一能做的缓解。
	//
	// 验证期先关过：成员连接有下行判活（memberDeadAfter），App 层有每 10 分钟的
	// 端到端自检 —— 「数据面已经失效」能自己发现并重建。但 ECMP 路径劣化不属于
	// 「失效」，自检看不出来，只能靠定时换端口，所以验证期结束后重新开回来。
	recycleEvery = envRecycleEvery()

	// recycleBusyBytes 是「正在传大量数据」的门槛：采样一分钟超过这个数就推迟。
	//
	// 20 MB/分钟 = 333 KB/s，约为隧道实测上限（542 KB/s）的 60% —— 只有接近跑满
	// 带宽时才推迟。原来取 5 MB（83 KB/s）太低：实测 Pi 节点空闲也有 20~33 KB/s，
	// 稍有活动就会越过它，导致每次重建都被推迟、定时器等于没装。
	//
	// 类型跟 Stats 的计数器对齐（uint64），省掉比较处再转一次。
	recycleBusyBytes uint64 = 20 << 20

	// recycleBusyProbe 是判定「忙不忙」的采样时长。
	recycleBusyProbe = time.Minute

	// recycleRetry 是「太忙、推迟」之后重新检查的间隔。
	recycleRetry = 10 * time.Minute

	// recycleMaxDeferrals 是最多连续推迟次数（6 次 × 10 分钟 = 最长多活 1 小时）。
	//
	// 没有上限时，链路劣化导致吞吐卡顿、或节点持续中等流量（>20MB/分钟，仅为链路峰值
	// 的六成）时，每次检查都判「忙」而无限推迟，周期重建形同虚设——恰好把最需要换端口
	// 摆脱烂 ECMP 路径的那批连接永远留在原连接上。超过上限后强制重建（只断约 3 秒）。
	recycleMaxDeferrals = 6

	// recycleDelay 是定期重建后到重连之间的等待，比 Backoff 的 10 秒起步短得多。
	//
	// 主动断开的 TCP 会立刻发 FIN/RST，不存在「对端还在收尾」的情况；3 秒够完成
	// TLS 握手 + JOIN。缩短它的意义在于 uptime：对外部 Pi 节点来说，这段时间
	// 转发端口是关的，入站连接会失败重试。48 小时断 3 秒 ≈ 99.998%。
	recycleDelay = 3 * time.Second
)

// defaultRecycleEvery 是定期重建的默认周期：48 小时开启；ANTAPP_RECYCLE=0/off 关闭。
const defaultRecycleEvery = 48 * time.Hour

// envRecycleEvery 从 ANTAPP_RECYCLE 读取定期重建周期：0 / off 关闭，
// 其余按 Go duration 解析（8h、12h、30m）。
//
// 非法值退回默认（48 小时）而不是关闭：这个开关现在是「默认开、环境变量可调」，
// 设错了退回默认比意外关掉兜底更安全；启动日志会把实际生效的值打出来。
func envRecycleEvery() time.Duration {
	v := strings.TrimSpace(os.Getenv("ANTAPP_RECYCLE"))
	if v == "" {
		return defaultRecycleEvery
	}
	if v == "0" || strings.EqualFold(v, "off") {
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return defaultRecycleEvery
	}
	return d
}

// cnDuration 把周期转成中文（小时/分钟/秒），给日志里给用户看；
// time.Duration 自带的 "24h0m0s" 对用户不友好。
func cnDuration(d time.Duration) string {
	if d <= 0 {
		return "0"
	}
	hours := int(d / time.Hour)
	minutes := int((d % time.Hour) / time.Minute)
	secs := int((d % time.Minute) / time.Second)
	parts := make([]string, 0, 3)
	if hours > 0 {
		parts = append(parts, fmt.Sprintf("%d 小时", hours))
	}
	if minutes > 0 {
		parts = append(parts, fmt.Sprintf("%d 分钟", minutes))
	}
	if hours == 0 && minutes == 0 && secs > 0 {
		parts = append(parts, fmt.Sprintf("%d 秒", secs))
	}
	return strings.Join(parts, " ")
}

// recycleAt 到点返回 errScheduledRecycle，让上层把会话重建一次。
//
// 只在真正空闲时动手：先采样一分钟，这期间收发合计超过 recycleBusyBytes 就推迟
// 一轮。用户正在用网时被打断十几秒，比他不点重连更难受。
func (s *clientSession) recycleAt(ctx context.Context) error {
	if recycleEvery <= 0 {
		return nil
	}
	dueAt := time.Now().Add(recycleEvery)
	timer := time.NewTimer(time.Until(dueAt))
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}

		tx0, rx0 := s.stats.TxWritten.Load(), s.stats.RxBytes.Load()
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(recycleBusyProbe):
		}
		busy := s.stats.TxWritten.Load() - tx0 + s.stats.RxBytes.Load() - rx0
		if busy >= recycleBusyBytes && s.recycleDeferrals < recycleMaxDeferrals {
			s.recycleDeferrals++
			// 推迟这条要单独打：它是唯一能解释「为什么本该 48 小时断一次却没断」的线索。
			// 带推迟次数、本次采样量和 RTT —— 只看次数分不清是「一直有人用」还是
			// 「链路劣化但流量刚好越线」，后者才需要人工介入。
			s.log.Info("正在传输数据，推迟自动重建连接",
				"deferrals", s.recycleDeferrals,
				"max_deferrals", recycleMaxDeferrals,
				"sampled_mb", busy/(1<<20),
				"deferred_for", time.Since(dueAt).Round(time.Second),
				"rtt_ms", s.stats.RTT().Milliseconds())
			timer.Reset(recycleRetry)
			continue
		}
		if s.recycleDeferrals >= recycleMaxDeferrals {
			s.log.Info("推迟自动重建已达上限，强制重建以恢复链路", "deferrals", s.recycleDeferrals)
		}

		// 到点这里不打日志：返回后 Run 会打出「会话结束 reason=定期重建连接…」，
		// 同一件事报两遍只会让人以为断了两次。
		return errScheduledRecycle
	}
}

// watchDataPath 定期检查「数据面还在不在动」。
//
// 控制连接活着不代表数据面通：控制走 slot 0、业务数据走成员连接，成员全挂时面板
// 照样显示「已连接」，而所有上行都被 emptySlotDrops 丢掉 —— 用户看到的就是「用着
// 用着突然没网，断开重连才好」，日志里却一条线索都没有（成员补拨失败只记 Debug）。
//
// 这里只观察、不改行为，把两种可疑状态写进日志：
//   - 有上行却长时间收不到任何下行（下行那条路断了）
//   - 成员连接持续不足（上行正在被丢）
//
// dataPathSample 是数据面观察的采样间隔。var 而不是 const：测试要把它压到毫秒级。
var dataPathSample = 30 * time.Second

func (s *clientSession) watchDataPath(ctx context.Context) {
	ticker := time.NewTicker(dataPathSample)
	defer ticker.Stop()

	var lastTx, lastRx uint64
	var noRxSamples, lowMemberSamples int

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tx, rx := s.stats.TxBytes.Load(), s.stats.RxBytes.Load()
			live := s.liveCount()

			// TxBytes 只统计业务包（心跳走 TypePing 不计入），所以「有上行没下行」
			// 是一个干净的信号：用户在发包，但对端一个字节都没回来。
			if tx > lastTx && rx == lastRx {
				noRxSamples++
			} else {
				noRxSamples = 0
			}

			if s.members > 1 && live < s.members {
				lowMemberSamples++
			} else {
				lowMemberSamples = 0
			}

			// 连续两个采样（60 秒）才报，避免短暂波动吵人；之后每 5 分钟提醒一次。
			// 三个丢包数字都要带上：只报空槽的话，队列满导致的「上行明明在发却收不到」
			// 会显示成「丢 0 批」，把人引向下行链路，而真正原因是成员写不动。
			if noRxSamples == 2 || (noRxSamples > 2 && noRxSamples%10 == 0) {
				s.log.Warn(fmt.Sprintf("数据面单向：有上行无下行（连接 %d/%d，丢 槽空%d 队列%d 读%d）",
					live, s.members,
					s.tunnel.Drops.EmptySlot.Load(),
					s.tunnel.Drops.SlotQueueFull.Load(),
					s.tunnel.Drops.PktChFull.Load()))
			}
			if lowMemberSamples == 2 || (lowMemberSamples > 2 && lowMemberSamples%20 == 0) {
				s.log.Warn(fmt.Sprintf("成员不足，上行在丢（连接 %d/%d，丢 %d 批）",
					live, s.members, s.tunnel.Drops.EmptySlot.Load()))
			}

			lastTx, lastRx = tx, rx
		}
	}
}

// pumpFromTunnel：隧道来的 IP 包写进网卡，交给 Windows 内核处理。
func (s *clientSession) pumpFromTunnel(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return nil
		}
		typ, payload, err := proto.ReadFrame(s.slot(0))
		if err != nil {
			return fmt.Errorf("读隧道: %w", err)
		}
		s.touchCtrl()
		switch typ {
		case proto.TypeIP:
			if s.tunnel.inv.UseUDP() || s.udp != nil {
				return fmt.Errorf("UDP 模式拒收 TCP 控制连接上的业务数据，不回退 TCP")
			}
			s.trace.Record("rx", 0, payload)
			if _, err := s.dev.Write(payload); err != nil {
				return fmt.Errorf("写网卡: %w", err)
			}
			s.stats.RxBytes.Add(uint64(len(payload)))
		case proto.TypePing:
			if err := s.write(proto.TypePong, payload); err != nil {
				return fmt.Errorf("回 PONG: %w", err)
			}
		case proto.TypePong:
			if len(payload) == 8 {
				sent := int64(binary.BigEndian.Uint64(payload))
				s.stats.observeRTT(time.Duration(time.Now().UnixNano() - sent))
			}
		case proto.TypeBye:
			return fmt.Errorf("服务端断开连接: %s", string(payload))
		}
	}
}

// pumpFromDevice：把网卡上出现的包（内核要发往外网的包）送进隧道。
//
// 包来自 Tunnel 的全局读循环（pktCh），这里不再直接碰设备 —— 会话重拨时这条
// goroutine 能被 ctx 立刻叫醒，不会像以前那样卡在阻塞的 dev.Read 上、非要等下一个
// 包到来才退出（那一等就积累旧 reader，还会抢新会话的包）。
//
// 写合并：首包选定槽位后，非阻塞地从 pktCh 继续收割同槽的现成包，拼成单缓冲一次
// 写出——外层 TLS 记录数量减半。收不到就停，绝不等待。
func (s *clientSession) pumpFromDevice(ctx context.Context) error {
	if s.tunnel.inv.UseUDP() && s.udp == nil {
		return fmt.Errorf("UDP 数据通道未就绪，不回退 TCP")
	}
	batch := make([]byte, 0, proto.MaxBatchBytes)
	defer func() { s.discardStaleBatch(len(batch)) }()
	for {
		if ctx.Err() != nil {
			return nil
		}
		var pkt []byte
		select {
		case <-ctx.Done():
			return nil
		case pkt = <-s.tunnel.pktCh:
		}
		if s.isClosed() {
			return nil
		}
		pktLen := len(pkt)
		// UDP 数据通道：一个 IP 包就是一个 UDP 包，不分槽、不做写合并。
		// 丢了就丢了 —— 内层应用自己的 TCP 会重传。
		if s.udp != nil {
			s.trace.Record("tx", 0, pkt)
			s.stats.TxBytes.Add(uint64(pktLen))
			if ctx.Err() != nil || s.isClosed() {
				s.discardStaleBatch(pktLen)
				return nil
			}
			n, err := s.udp.send(ctx, pkt)
			if err != nil {
				if ctx.Err() != nil || s.isClosed() {
					s.discardStaleBatch(pktLen)
					return nil
				}
				if s.udp.isClosed() {
					// keepalive 已经判定这条 UDP 通道失效并关掉了它。结束会话让 Run
					// 重建 —— 重建出来的仍是 UDP 通道，不切 TCP。
					return fmt.Errorf("UDP 数据通道已失效（准备重建）: %w", err)
				}
				s.log.Debug("UDP 上行发送失败", "err", err)
				s.tunnel.Drops.UplinkBytes.Add(int64(pktLen))
			} else {
				// 真正写进 UDP socket 的密文字节。UDP 路径没有队列满/空槽，
				// 这里是唯一能判断「数据到底发出去没有」的量。TxBytes 记明文长度、
				// 这里记密文长度，两者不可相减。
				s.stats.TxWritten.Add(uint64(n))
			}
			continue
		}
		k := s.flowSlot(pkt)
		_, conn, _ := s.writeSlotData(k)
		s.trace.Record("tx", k, pkt)
		s.stats.TxBytes.Add(uint64(pktLen))

		batch = proto.AppendHeader(batch[:0], proto.TypeIP, pktLen)
		batch = append(batch, pkt...)

		// 收割同槽的现成包：不等待、批量不超上限
		processed := len(batch)
		for processed < proto.MaxBatchBytes-proto.HeaderSize-proto.MaxPayload {
			if ctx.Err() != nil || s.isClosed() {
				return nil
			}
			var more []byte
			select {
			case more = <-s.tunnel.pktCh:
			default:
			}
			if more == nil {
				break
			}
			kk := s.flowSlot(more)
			_, nextConn, _ := s.writeSlotData(kk)
			s.trace.Record("tx", kk, more)
			if kk != k || nextConn != conn {
				s.enqueueOn(k, conn, batch)
				k, conn = kk, nextConn
				batch = batch[:0]
			}
			batch = proto.AppendHeader(batch, proto.TypeIP, len(more))
			batch = append(batch, more...)
			s.stats.TxBytes.Add(uint64(len(more)))
			processed += proto.HeaderSize + len(more)
		}

		if ctx.Err() != nil || s.isClosed() {
			return nil
		}
		s.enqueueOn(k, conn, batch)
		batch = batch[:0]
	}
}

// enqueue 把一批上行投递给槽 k 的写协程，立即返回。
func flushBatch(s *clientSession, k int, batch []byte) error {
	_, conn, _ := s.writeSlotData(k)
	return flushBatchOn(context.Background(), s, k, conn, batch)
}

func flushBatchOn(ctx context.Context, s *clientSession, k int, expected net.Conn, batch []byte) error {
	if len(batch) == 0 {
		return nil
	}
	if ctx.Err() != nil {
		s.discardStaleBatch(len(batch))
		return nil
	}
	actual, conn, mu := s.writeSlotData(k)
	if conn == nil {
		// 槽空（成员断了或正在补）：丢掉这批，等成员回来。绝不能落回控制连接 ——
		// 那是心跳通道，数据挤上去面板延迟立刻上千（实测过）。
		//
		// 前 200 批只进 Debug：隧道刚建立时成员连接还在建（实测 1~2 秒），这段时间
		// 丢几批是正常的，内层 TCP 会重传。打成 Warn 的话每次重连都亮一个 ▲，
		// 用户会以为出了故障（已经有人这么问过）。
		//
		// 持续丢到 200 批以上才 Warn —— 那说明成员是真的补不上，不是启动瞬间。
		//
		// 文案要短到一行放得下：原来那条约 90 宽度，界面上被截成「内层 TCP 会重传）…」，
		// 关键的两个数字（几条连上、丢了多少批）反而看不见。和 watchDataPath 里
		// 同类告警用同一句话，两个场景看起来才是一回事。
		n := s.tunnel.Drops.EmptySlot.Add(1)
		s.tunnel.Drops.UplinkBytes.Add(int64(len(batch)))
		if n == 200 || (n > 200 && n%1000 == 0) {
			s.log.Warn(fmt.Sprintf("成员不足，上行在丢（连接 %d/%d，丢 %d 批）",
				s.liveCount(), s.members, n))
		}
		return nil
	}
	if ctx.Err() != nil || s.isClosed() || conn != expected {
		s.discardStaleBatch(len(batch))
		return nil
	}
	mu.Lock()
	defer mu.Unlock()
	if ctx.Err() != nil || s.isClosed() || conn != expected || s.slotConn(actual) != expected {
		s.discardStaleBatch(len(batch))
		return nil
	}
	// SetWriteDeadline 在连接已关时就会失败，所以它和 Write 的失败要一起分流：
	// 只处理 Write 的话，"对端已经关了"这条最常见的路径会绕过日志与摘槽。
	werr := conn.SetWriteDeadline(time.Now().Add(slotWriteTimeout))
	var wrote int
	if ctx.Err() != nil {
		s.discardStaleBatch(len(batch))
		return nil
	}
	if werr == nil {
		wrote, werr = conn.Write(batch)
	}
	if wrote > 0 {
		// 真正落到外层连接的字节。和 TxBytes（网卡读到的量）分开记，差值就是
		// 「读到了但没发出去」—— 队列满、空槽、写失败都会体现在这个差值里。
		s.stats.TxWritten.Add(uint64(wrote))
	}
	if werr != nil {
		if s.sessionEnded() {
			// 会话收尾：槽位连接随会话一起关，写失败是预期内的竞态，记成 ERROR 会误导排障
			s.log.Debug("会话收尾中写隧道失败", connLogAttrs(werr, conn, "slot", k, "bytes", len(batch))...)
			return fmt.Errorf("写隧道: %w", werr)
		}
		if actual > 0 {
			// 一条成员连接出问题不该重启整条隧道：摘掉它，让维护协程补一条新的。
			// dropSlot 会关连接、读循环随后也会失败，但那边按 reason=="本端关闭"
			// 降级成 Debug，所以断开这件事只在这里 Warn 一次。
			s.dropSlot(actual, conn)
			n := s.tunnel.Drops.MemberDrop.Add(1)
			s.log.Warn("成员连接写不动，已摘除", "slot", actual,
				"reason", connBrokenReason(werr), "drops", n)
			return nil
		}
		s.log.Error("写隧道失败", connLogAttrs(werr, conn, "slot", actual, "bytes", len(batch))...)
		return fmt.Errorf("写隧道: %w", werr)
	}
	return nil
}

// dropSlot 摘掉写不动的成员连接。关闭放在锁外，避免持锁做 IO。
func (s *clientSession) dropSlot(k int, conn net.Conn) {
	s.mu.Lock()
	if k > 0 && k < len(s.slots) && s.slots[k] == conn {
		s.slots[k] = nil
	}
	s.mu.Unlock()
	_ = conn.Close()
}

func (s *clientSession) heartbeat(ctx context.Context) error {
	send := func() error {
		ts := make([]byte, 8)
		binary.BigEndian.PutUint64(ts, uint64(time.Now().UnixNano()))
		return s.write(proto.TypePing, ts)
	}
	// 内核 RTT 优先，读不到（老系统 / 非 Windows / 连接太新）就清零回退到 PING 口径。
	sampleKernel := func() {
		if rtt, ok := readKernelRTT(s.slotConn(0)); ok {
			s.stats.setKernelRTT(rtt)
		} else {
			s.stats.setKernelRTT(0)
		}
	}
	if err := send(); err != nil {
		return err
	}
	sampleKernel()

	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if idle := time.Since(time.Unix(0, s.ctrlSeen.Load())); idle > deadAfter {
				return fmt.Errorf("控制连接超过 %s 没收到任何帧，判定链路已死", deadAfter)
			}
			if err := send(); err != nil {
				return fmt.Errorf("发 PING: %w", err)
			}
			sampleKernel()
		}
	}
}
