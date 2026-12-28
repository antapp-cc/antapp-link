package client

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/antapp-cc/antapp-link/internal/pki"
	"github.com/antapp-cc/antapp-link/internal/update"
)

// App 把「连接 / 断开 / 自愈 / 状态」串起来。托盘只是它的一个界面，
// 所以这里不含任何界面代码，逻辑可以单独测。
type App struct {
	inv       pki.Invite
	invSource string
	rootDir   string
	statePath string
	log       *slog.Logger
	noNetCfg  bool

	mu            sync.Mutex
	snapshot      Snapshot
	cfg           NetConfig
	dev           Device
	tunnel        *Tunnel
	watcher       *sessionWatcher
	cancel        context.CancelFunc
	running       bool
	connecting    bool
	disconnecting bool
	shuttingDown  bool
	// rebuilding 只授权该源隧道完成一次自动重建，手动连接/断开会撤销它。
	rebuilding *Tunnel
	lastError  string

	// connectCtx/connectCancel 是本次连接尝试的上下文，CancelConnect 取消它。
	// 只覆盖到「接管网络之前」：一旦开始改路由就必须走完，否则会留下半接管状态。
	// connectCtx/connectCancel 是本次连接尝试的上下文，CancelConnect 取消它。
	// connectCancelable 记录是否还处在可取消阶段（Apply 之前），供界面决定按钮该写
	// 「取消连接」还是「连接中…」—— 过了那个点还显示可取消、点下去没反应更让人困惑。
	connectCtx        context.Context
	connectCancel     context.CancelFunc
	connectCancelable bool

	checker *update.Checker
	pending *update.Manifest

	// pendingRestore 是「网络还原失败、还欠一次还原」的现场。
	//
	// 没有它的话，Disconnect 在 Restore 之前就把 snapshot/cfg 清空了，失败后第二次
	// 调用命中「没有运行中的连接」直接返回 nil —— 用户以为断干净了，实际上路由和
	// DNS 还指着已经拆掉的隧道，解析全超时。有它之后重复断开会真的重试。
	pendingRestore *pendingRestoreState

	// updating 表示正在做版本交接（断开 → 替换 → 等新版确认）。这段时间旧版
	// 已经让出单实例锁，必须禁止自动重连和手动连接：再接管网络就可能和新版
	// 并发改 DNS/路由（复审第 4 项）。收不回锁时会一直保持 true，直到用户关掉
	// 这个窗口。
	updating bool

	orderTrace *OrderTracer
}

// pendingRestoreState 是一次没做完的网络还原。
type pendingRestoreState struct {
	reload   bool
	snap     Snapshot
	cfg      NetConfig
	noNetCfg bool

	// watch 是还记着一笔未完成迁移的出口守护。App 已经把它从运行状态里摘掉了，
	// 只有留在这里，下一次断开才能接着把那张网卡上的残留撤干净。
	watch *sessionWatcher
}

// revertPendingFn 撤掉 watcher 手里那笔没完成的迁移，并交出那张网卡还没撤干净的
// 原始现场（App 要落盘给下次启动自愈用）。Windows 上的实现在 watcher_windows.go
// 的 init 里，它能读到 pending；其它平台没有迁移这回事。
var revertPendingFn = func(w *sessionWatcher) (Snapshot, error) {
	return Snapshot{}, w.revertPending()
}

type Option func(*App)

// WithNoNetCfg 让客户端只建隧道、只配好虚拟网卡，但**不动路由和 DNS**。
//
// 用途是联调：端口转发这条链路（服务端 DNAT → 隧道 → Windows 内核 → Pi Node）
// 可以在完全不碰现有网络的前提下验完。
func WithNoNetCfg() Option {
	return func(a *App) { a.noNetCfg = true }
}

// WithOrderTrace 把每个进出隧道的包（方向、槽位、五元组、seq）记到文件，
// 用来断言「同一内层流是否始终走同一个槽」——抓包工具的时间戳做不到这件事。
// 不传这个 Option 时 tracer 为 nil，数据面只多一次 nil 判断。
func WithOrderTrace(path string) Option {
	return func(a *App) {
		tr, err := NewOrderTracer(path)
		if err != nil {
			a.log.Warn("顺序追踪未能启用", "path", path, "err", err)
			return
		}
		a.orderTrace = tr
		a.log.Info("顺序追踪已启用", "file", path)
	}
}

func NewApp(inv pki.Invite, rootDir string, logger *slog.Logger, opts ...Option) *App {
	if logger == nil {
		logger = slog.Default()
	}
	// netcfg 那层不持有 logger，但「分流写了多少条路由」必须能看见，
	// 否则路由没生效就只能靠猜。
	logf = func(format string, args ...any) { logger.Info(fmt.Sprintf(format, args...)) }
	app := &App{
		inv:       inv,
		rootDir:   rootDir,
		statePath: StatePath(rootDir),
		log:       logger,
		checker:   update.NewChecker(Version),
	}
	for _, opt := range opts {
		opt(app)
	}
	// 分流网段表：外部文件优先，内置兜底；后台每天自动刷新
	SetRouteTablePath(filepath.Join(RuntimeDir(rootDir), routeTableFileName))
	go app.routeTableRefresher()
	return app
}

// RootDir 是客户端的工作根目录（安装后就是安装目录本身）。
// config/、logs/、data/ 三个子目录都挂在它下面，见 paths.go。
func (a *App) RootDir() string { return a.rootDir }

// Log 给界面层用：界面需要记一些只有它才知道的事（比如检测到连接码被外部改了）。
func (a *App) Log() *slog.Logger { return a.log }

// Configured 表示是否已经导入过连接码。
//
// 没导入时界面照样要起来并引导用户去导入 —— 而不是程序一启动就弹个「没有连接码」
// 然后退出，那样用户装完根本看不到界面。
func (a *App) Configured() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.configuredLocked()
}

func (a *App) configuredLocked() bool { return a.inv.Server != "" }

// HealIfNeeded 在启动时还原上次残留的网络配置。
//
// state.json 存在就代表上次没干净退出。留着坏路由和坏 DNS 会让用户整机断网，
// 而且光把程序重启也救不回来 —— 所以这一步必须在连接之前无条件执行。
func (a *App) HealIfNeeded() error {
	// 联调模式承诺过不碰网络，连自愈也不做
	if a.noNetCfg {
		return nil
	}

	a.mu.Lock()
	inv := a.inv
	a.mu.Unlock()

	snap, exists, err := LoadSnapshot(a.statePath)
	if !exists {
		if err == nil {
			return nil
		}
		// 文件存在但读不到（被占用/ACL/IO 错误）：网络可能还被接管着，不能当没事发生。
		// 与下面的"文件损坏"分支一样先做保守还原，再挡住新连接等用户确认；否则用户
		// 只能手动删 state.json 才能再连。
		a.log.Warn("状态文件无法读取，做一次保守还原", "err", err)
		cfg := BuildNetConfig(inv)
		restoreErr := restoreSnapshotFn(Snapshot{}, cfg)
		a.mu.Lock()
		// reload 留着：用户点断开重试时先从磁盘重读，文件恢复可读就按真实现场还原。
		a.pendingRestore = &pendingRestoreState{snap: Snapshot{}, cfg: cfg, noNetCfg: a.noNetCfg, reload: true}
		if restoreErr != nil {
			a.lastError = "状态文件无法读取，保守还原未完成: " + restoreErr.Error()
		} else {
			a.lastError = "状态文件无法读取，DNS 可能没有恢复正确，请断开重试一次"
		}
		a.mu.Unlock()
		return fmt.Errorf("读取网络恢复状态失败（已做保守还原）: %w", err)
	}

	// inv 在这里多半是零值：自愈跑在界面选中连接码之前（App 以「未配置」状态启动）。
	// 所以还原要用的隧道网关/云服地址一律取自快照，cfg 只是旧快照的回退值；连快照
	// 都坏了的时候，至少还能靠隧道网卡上前缀整批清扫把 /1 路由撤掉。
	cfg := BuildNetConfig(inv)

	if err != nil {
		// 快照本身坏了，DNS 原值已无从得知。至少把接管路由和隧道地址撤掉，
		// 否则用户会一直卡在「所有流量都进了一条没人读的网卡」。
		a.log.Warn("状态文件损坏，做一次保守还原（DNS 可能需要手动确认）", "err", err)
		restoreErr := restoreSnapshotFn(Snapshot{}, cfg)
		_ = RemoveSnapshot(a.statePath)
		// 保守还原不保证 DNS 恢复正确，所以仍然要挡住新连接：让用户先重试一次
		// 断开（会走 restoreNetwork），而不是让 Connect 把半接管现场存成新快照。
		a.mu.Lock()
		a.pendingRestore = &pendingRestoreState{snap: Snapshot{}, cfg: cfg, noNetCfg: a.noNetCfg}
		if restoreErr != nil {
			a.lastError = "状态文件损坏，保守还原未完成: " + restoreErr.Error()
		} else {
			a.lastError = "状态文件损坏，DNS 可能没有恢复正确，请断开重试一次"
		}
		a.mu.Unlock()
		return err
	}

	a.log.Info("发现上次残留的网络配置，先还原", "captured_at", snap.CapturedAt)
	if err := restoreSnapshotFn(snap, cfg); err != nil {
		// 启动自愈失败同样必须设门禁：不设的话用户随后点连接，Capture 会把当前这个
		// 「半接管」现场当成新快照存下来，把磁盘上正确的恢复信息覆盖掉 —— 之后
		// 再自愈也还原不回去了。运行时的 Disconnect 失败已有同样的门禁，这里补齐。
		a.mu.Lock()
		a.pendingRestore = &pendingRestoreState{snap: snap, cfg: cfg, noNetCfg: a.noNetCfg}
		a.lastError = "启动自愈失败：" + err.Error()
		a.mu.Unlock()
		return fmt.Errorf("还原上次的网络配置失败: %w", err)
	}
	if err := RemoveSnapshot(a.statePath); err != nil {
		a.log.Warn("删除状态文件失败", "err", err)
	}
	return nil
}

// Connect 接管网络并启动隧道。幂等：已经连上时直接返回。
//
// 这里刻意只把「检查状态 / 置标志 / 拷贝出需要的字段」放在锁里，真正的连接过程
// （探测服务端、抓网络现场、改路由）全在锁外做。早先整段都持锁，而界面每秒都会
// 调 Status() 抢同一把锁 —— 结果点几下按钮界面就「未响应」。
func (a *App) Connect() error { return a.connect(nil) }

func (a *App) connect(source *Tunnel) error {
	a.mu.Lock()
	if source != nil && a.rebuilding != source {
		a.mu.Unlock()
		return nil
	}
	a.rebuilding = nil
	switch {
	case a.shuttingDown:
		a.mu.Unlock()
		return errors.New("正在退出程序，请稍候")
	case a.updating:
		// 旧版已经把单实例锁让给新版（或马上要让），这时再接管网络就可能两个进程
		// 并发改 DNS/路由。等更新失败恢复所有权后才会放行。
		a.mu.Unlock()
		return errors.New("正在更新到新版本，请稍候")
	case a.disconnecting:
		a.mu.Unlock()
		return errors.New("正在断开，请稍候")
	case a.connecting:
		a.mu.Unlock()
		return errors.New("正在连接，请稍候")
	case a.running:
		a.mu.Unlock()
		return nil
	case a.pendingRestore != nil:
		// 上一次断开没把网络还原干净。这时候去抓网络现场，抓到的是「半接管」状态
		// （DNS 还指着隧道网关、/1 路由还在），存进快照就把磁盘上本来正确的恢复
		// 信息覆盖掉了 —— 之后自愈再也还原不回去。
		a.mu.Unlock()
		return errors.New("上次断开的网络还没有还原干净，请再点一次「断开连接」重试还原")
	case !a.configuredLocked():
		a.mu.Unlock()
		return errors.New("还没有连接码，请先在界面上点「导入连接码」")
	}
	a.connecting = true
	inv, noNetCfg, statePath := a.inv, a.noNetCfg, a.statePath
	// 整段连接尝试共用一个可取消的 ctx：用户点「取消连接」时，probe 以及它之后的
	// 抓网络现场、落盘都还有机会中止（接管网络那一步之后不再中止，理由见 connectSlow）。
	ctx, cancel := context.WithCancel(context.Background())
	a.connectCtx, a.connectCancel, a.connectCancelable = ctx, cancel, true
	a.mu.Unlock()

	err := a.connectSlow(inv, noNetCfg, statePath)

	a.mu.Lock()
	a.connecting = false
	a.connectCtx, a.connectCancel, a.connectCancelable = nil, nil, false
	// 用户主动取消不是故障，别记进 lastError（界面会把它当错误显示出来）
	if err != nil && !errors.Is(err, errConnectCanceled) {
		a.lastError = err.Error()
	}
	rebuild := a.rebuilding
	if rebuild != nil && a.tunnel != rebuild {
		rebuild = nil
	}
	a.mu.Unlock()
	cancel()
	if rebuild != nil {
		go rebuild.RebuildDevice()
	}
	return err
}

// errConnectCanceled 表示这次连接尝试被用户主动取消。调用方据此把它与真正的故障区分开。
// restoreSnapshotFn 是网络还原的注入点：真实实现会改 DNS 和路由，单测必须替换成
// no-op，否则会动到跑测试的这台机器。
var restoreSnapshotFn = func(s Snapshot, cfg NetConfig) error { return s.Restore(cfg) }

var errConnectCanceled = errors.New("连接已取消")

// CancelConnect 中断正在进行的连接尝试。
//
// 覆盖到「接管网络之前」为止：probe、抓网络现场、落盘都可以中止。Apply 一旦开始改路由
// 就不再理会取消 —— 半接管状态比让用户多等几秒糟得多。
func (a *App) CancelConnect() {
	a.mu.Lock()
	a.rebuilding = nil
	cancel := a.connectCancel
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// CanCancelConnect 报告这次连接尝试是否还处在可取消阶段（Apply 之前）。
// 界面据此决定按钮写「取消连接」还是「连接中…」。
func (a *App) CanCancelConnect() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.connectCancel != nil && a.connectCancelable
}

// connectSlow 干连接这件慢活，全程不持有 a.mu。
func (a *App) connectSlow(inv pki.Invite, noNetCfg bool, statePath string) error {
	// 本次尝试的取消信号（见 Connect）。接管网络之前的每一步之间都查一次；Apply 之后
	// 不再查 —— 那时已经动过路由，半途退出会留下半接管状态，比多等一会儿糟得多。
	a.mu.Lock()
	ctx := a.connectCtx
	a.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}

	cfg := BuildNetConfig(inv)
	dev, err := OpenDevice()
	if err != nil {
		return err
	}

	if noNetCfg {
		if err := ConfigureAdapter(cfg); err != nil {
			_ = dev.Close()
			return fmt.Errorf("配置隧道网卡失败: %w", err)
		}
		return a.startTunnel(cfg, dev, inv, nil)
	}

	// 先确认服务端真的连得上，再动用户的网络。
	// 顺序反过来的话，服务端不可达时用户要白白经历「网络被接管 → 自检失败 → 再还原」
	// 这十几秒的断网 —— 这种体验不能有第二次。
	// 探测超时与 tunnel.handshakeTimeout 同界：探测本身也要走 dial + TLS 握手，在高丢包
	// 链路上同样会被重传拖过 12 秒，失败就白跑一次「不接管网络」的尝试，用户看到的是
	// 反复「连接失败」。
	//
	// probeServer 内部不得再压更短的硬编码超时，否则这里放宽多少都白费（曾经就是如此：
	// 外面从 12 秒改到 30 秒，里面 dial 写死 8 秒照旧先到）。
	probeCtx, cancelProbe := context.WithTimeout(ctx, probeTimeout)
	probeErr := a.probeServer(inv, probeCtx)
	cancelProbe()
	if probeErr != nil {
		_ = dev.Close()
		if errors.Is(probeErr, context.Canceled) {
			return errConnectCanceled
		}
		// 直接透传原因，不再包一层"连接服务端失败"：调用方打日志时标题已经是
		// 「连接失败」，再包一层就变成「连接失败 错误=连接服务端失败：连接被拒绝」，
		// 同一个意思说两遍，还把行撑过宽度上限。
		return probeErr
	}

	if err := ctx.Err(); err != nil {
		_ = dev.Close()
		return errConnectCanceled
	}
	snap, err := Capture(cfg)
	if err != nil {
		_ = dev.Close()
		return fmt.Errorf("抓取网络现场失败: %w", err)
	}
	// 先落盘再动网络：之后任何一步崩掉，下次启动都还能靠它把网络救回来
	if err := SaveSnapshot(statePath, snap); err != nil {
		_ = dev.Close()
		return fmt.Errorf("写状态文件失败: %w", err)
	}
	// 最后一个检查点：Apply 一旦开始改路由就必须走完，不能再中途退出。
	// 这时状态文件已经落地，取消的话要把它一起清掉，免得下次启动拿它去"自愈"一个
	// 其实从没被接管的网络。
	if err := ctx.Err(); err != nil {
		_ = RemoveSnapshot(statePath)
		_ = dev.Close()
		return errConnectCanceled
	}
	// 过了这个点就不可取消了（Apply 一开始改路由就必须走完），界面也要据此改口
	a.mu.Lock()
	a.connectCancelable = false
	a.mu.Unlock()
	// 接管网络会触发 NCSI 的首次主动探测；必须在这之前就把探测参数指到隧道
	// 网关。否则 Windows 会先用默认的微软地址探一轮，判断成「无 Internet」后
	// 再改注册表，部分机器要等约 30 秒陈旧阈值才刷新任务栏（实测）。
	if target, ok := ncsiProbeTarget(cfg.Gateway); ok && snap.NCSIProbeHostArmed {
		if err := installNCSIProbe(target, snap); err != nil {
			a.log.Warn("预置系统 Internet 探测参数失败", "err", err)
		}
	}
	if err := a.takeOver(&snap, cfg, statePath,
		(*Snapshot).Apply, SaveSnapshot, restoreSnapshotFn); err != nil {
		_ = dev.Close()
		return err
	}

	return a.startTunnel(cfg, dev, inv, &snap)
}

// takeOver 把接管配置写到系统上，并把 Apply 填好的分流所有权补写进快照。
//
// 前面那份快照是在 Apply 之前落的，那时还不知道实际铺了哪些分流。不补写的话，
// 普通连接（没发生过出口迁移）崩溃后磁盘上的 Split 是空的，自愈只能退回
// 「按网关 + metric」的形态扫描，可能碰掉形态相同的用户路由。
//
// apply/save/restore 由调用方传入：这三步真机上会改网络、写磁盘，单测靠桩
// 构造「系统已改完但写盘失败」这个别处复现不了的窗口。
func (a *App) takeOver(snap *Snapshot, cfg NetConfig, statePath string,
	apply func(*Snapshot, NetConfig) error,
	save func(string, Snapshot) error,
	restore func(Snapshot, NetConfig) error,
) error {
	if err := apply(snap, cfg); err != nil {
		// 网络已经改了一半，立刻还原，别把用户留在半截状态
		restoreErr := restore(*snap, cfg)
		if restoreErr != nil {
			// 还原也没成功：现场是「半接管」，必须和账本写盘失败走同一条契约，
			// 登记内存待还原 —— 否则下一次 Connect 会先 Capture 半接管现场再
			// SaveSnapshot，把磁盘上正确的恢复依据覆盖掉。
			// 状态文件也保留：下次启动自愈还能照着它恢复。
			a.mu.Lock()
			a.pendingRestore = &pendingRestoreState{snap: *snap, cfg: cfg}
			a.mu.Unlock()
			// 尽力把 Apply 已经生效的所有权（Split）写盘：重启自愈拿着它才能精确
			// 清掉自己写进去的路由；写不进去就退回形态扫描，内存现场不受影响。
			if serr := save(statePath, *snap); serr != nil {
				a.log.Warn("接管失败后的现场写盘失败（重启自愈将退回形态扫描）", "err", serr)
			}
			return fmt.Errorf("接管网络失败，且还原未完全成功（状态文件已保留，下次启动会重试）: %v / %w",
				restoreErr, err)
		}
		_ = RemoveSnapshot(statePath)
		return fmt.Errorf("接管网络失败（已还原）: %w", err)
	}

	// Apply 之后才有账本，这份账本落盘了才算接管完成。
	if err := save(statePath, *snap); err != nil {
		restoreErr := restore(*snap, cfg)
		if restoreErr != nil {
			// 系统改动已经生效，但账本写不进磁盘、网络也还不回去：留下 Apply 后
			// 这份完整现场（含 Split），让下一次断开接着还原，不能当成连接成功。
			a.mu.Lock()
			a.pendingRestore = &pendingRestoreState{snap: *snap, cfg: cfg}
			a.mu.Unlock()
			return fmt.Errorf("分流所有权写盘失败，且还原未完全成功（现场已保留，下次断开会重试）: %v / %w",
				restoreErr, err)
		}
		_ = RemoveSnapshot(statePath)
		return fmt.Errorf("分流所有权写盘失败（已还原）: %w", err)
	}
	return nil
}

// startTunnel 登记隧道并拉起循环。只在写状态字段时短暂持锁。
func (a *App) startTunnel(cfg NetConfig, dev Device, inv pki.Invite, snap *Snapshot) error {
	ctx, cancel := context.WithCancel(context.Background())
	tunnel := NewTunnel(inv, dev, a.log)
	tunnel.Trace = a.orderTrace
	// 适配器被外力干掉时，重拨 TCP 救不了，要走一次完整的断开+连接
	// （重开设备、重新接管网络）。它是异步的：先 Disconnect 掉本循环，
	// 再走一遍 connectSlow 的全流程。
	tunnel.RebuildDevice = func() { a.rebuildTunnel(ctx, tunnel) }

	a.mu.Lock()
	a.cfg = cfg
	a.dev = dev
	a.tunnel = tunnel
	a.cancel = cancel
	a.running = true
	a.lastError = ""
	if snap != nil {
		a.snapshot = *snap
	}
	noNetCfg := a.noNetCfg
	a.mu.Unlock()

	go func() {
		if err := tunnel.Run(ctx); err != nil {
			a.log.Warn("隧道循环退出", connLogAttrs(err, nil)...)
		}
	}()
	// 定期重建的当前取值必须进日志：现场排查时要能确认这次跑的是「开着兜底」的版本，
	// 还是环境变量把周期改了。
	if recycleEvery > 0 {
		a.log.Info(fmt.Sprintf("定期重建连接已启用（每 %s）", cnDuration(recycleEvery)))
	} else {
		a.log.Info("定期重建连接已关闭（ANTAPP_RECYCLE=0 关闭）")
	}
	// 定期把运行状态写进日志，给「用着用着没网」留现场。
	//
	// 这类故障（20G 上下、不固定阈值）通常是某类资源随流量累积：goroutine 泄漏、
	// 内存增长、上行队列积压。等用户报「没网」时，单看那一刻什么都判断不了 ——
	// 所以每 10 分钟落一条，事后翻日志就能看出是哪一项在单调上涨。
	go a.watchRunStats(ctx, tunnel)
	// 这里不再打「已连接」：此刻隧道循环刚启动，TLS 握手和 HELLO_ACK 都还没完成。
	// 真正的连接结果由 tunnel.session 在握手成功后打一条，避免同一件事报两遍
	// （而且先报一次乐观的「已连接」，握手失败了还要再报一次失败，看着自相矛盾）。

	// 只有真接管了网络才自检：联调模式没动用户网络，出不去也不该由我们背
	if noNetCfg || snap == nil {
		return nil
	}

	// 网络出口守护：换 Wi-Fi/插网线/睡眠唤醒时自动迁移绕行路由、DNS、
	// 国内分流，并唤醒隧道立刻重连。失败不阻断连接，只是降级为旧行为
	// （出口变化后需手动断开重连）。
	w, err := startSessionWatcher(ctx, *snap, cfg, a.updateSnapshot, tunnel.Kick, tunnel.ReconnectNow)
	if err != nil {
		a.log.Warn("网络变化监听启动失败", "err", err)
	} else {
		a.mu.Lock()
		a.watcher = w
		a.mu.Unlock()
	}

	go a.watchHealth(ctx)
	// 连接建立后还要一直盯着：一次性自检管不到「用着用着才坏」的那一类
	go a.watchHealthLoop(ctx)
	return nil
}

// updateSnapshot 供 watcher 在迁移网络出口时更新接管现场，
// 保证断开还原时用的是最新状态。
//
// 必须同时落盘：只改内存的话，程序被强杀/掉电后启动自愈拿到的是旧网卡（迁移前那张）
// 的快照，没法准确恢复新网卡的原 DNS 和路由 —— 用户表现为重启后解析全超时。这正是
// 报告 4.1 复现的那条。
//
// 返回 error 是给 watcher 用的：落盘失败时它不能把这次迁移当成已提交（否则下次出口
// 变化就永远不会重试，磁盘上永远留着旧现场）。
func (a *App) updateSnapshot(s Snapshot) error {
	// 先落盘再改内存：写盘失败时迁移会中止，内存里不能留着这份「新出口恢复超集」，
	// 否则下一次 Disconnect 会按一份从未接管过的现场做多余还原。
	if err := SaveSnapshot(a.statePath, s); err != nil {
		a.log.Error("迁移后的网络快照写盘失败，崩溃恢复可能用到旧现场", "err", err)
		return err
	}
	a.mu.Lock()
	a.snapshot = s
	a.mu.Unlock()
	// 迁移提交也是「网络状态变了」：热重铺可能正拿着旧出口排队，代际不前进
	// 它就发现不了手里的现场已经过期，会把分流铺到已经换掉的网卡上。
	netEpoch.Add(1)
	return nil
}

// routeTableRefresher 让分流网段表长期保持最新：连接成功 1 分钟后拉一次，
// 之后每 24 小时一次；失败半小时后重试。拉取在后台协程执行，启动与
// 连接路径零影响。拉到新表且处于连接状态时，热重铺国内分流；
// 不在连接状态则落盘等下次连接生效。
func (a *App) routeTableRefresher() {
	a.waitConnected()
	time.Sleep(time.Minute)
	for {
		updated := fetchAndStoreRouteTable()
		if updated {
			a.hotApplyRouteTable()
		}
		if updated {
			time.Sleep(24 * time.Hour)
		} else {
			time.Sleep(30 * time.Minute)
		}
	}
}

// waitConnected 阻塞到隧道进入连接状态（轮询，1 秒粒度）。
func (a *App) waitConnected() {
	for !a.runningFast() {
		time.Sleep(time.Second)
	}
}

func (a *App) runningFast() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.running
}

// afterHotSnapshot 是「读完现场、还没拿到网络事务锁」这个窗口的注入点。
// 单测用它把一次出口迁移插进来，验证持锁后不会再用旧出口铺路由；生产为 nil。
var afterHotSnapshot func()

// hotApplyRouteTable 连接状态下按最新网段表热重铺国内分流。
func (a *App) hotApplyRouteTable() {
	// 代际必须在读快照之前取：读完到拿锁之间发生的迁移提交或还原都会让它前进，
	// 持锁后再比一次就能发现手里这份出口已经过期。
	epoch := netEpoch.Load()
	a.mu.Lock()
	running := a.running
	snap := a.snapshot
	table := ActiveCNRoutes()
	a.mu.Unlock()
	if afterHotSnapshot != nil {
		afterHotSnapshot()
	}
	if !running || len(snap.Pending) > 0 || len(snap.SplitLedgers) > 0 || snap.DefaultGateway == "" || snap.DefaultIfIndex == 0 ||
		refreshSplitRoutesHook == nil {
		return
	}

	// 和还原/迁移互斥。用 TryLock 而不是 Lock：热重铺是后台定时任务，晚一轮
	// 无所谓；如果阻塞等锁，一次正在进行的还原会让这个协程积压一堆待铺的表。
	if !netTxnMu.TryLock() {
		return
	}
	own := a.applySplitRoutes(epoch, snap.DefaultGateway, snap.DefaultIfIndex, table, snap)
	netTxnMu.Unlock()

	if own != nil {
		a.commitHotSplitLedger(snap, own)
	}
}

// applySplitRoutes 在持有网络事务锁后做最后一道校验再铺，返回最终账本。
//
// 代际变了说明排队期间有迁移提交了新出口或还原撤了网络，手里的网关和网卡
// 不再是当前的 —— 宁可不铺，下一轮会读到新值。
func (a *App) applySplitRoutes(epoch uint64, gw string, ifIndex int, table []string, snap Snapshot) *splitOwnership {
	if netEpoch.Load() != epoch {
		return nil
	}
	if !a.stillRunning() {
		return nil
	}

	// 热重铺要在动路由之前把「旧账本 + 预计新建」落盘，写盘口子只能由 App 提供
	// （它知道 state.json 在哪、接管现场长什么样）。注入的生命周期就是这一轮
	// 热重铺，读写都在 netTxnMu 内，天然串行。
	before := currentLiveSplitOwnership()
	hotSplitLedgerSink = func(own *splitOwnership) error {
		return SaveSnapshot(a.statePath, snapshotWithSplit(snap, own))
	}
	defer func() { hotSplitLedgerSink = func(*splitOwnership) error { return nil } }()

	refreshSplitRoutesHook(gw, ifIndex, table)
	after := currentLiveSplitOwnership()
	if netEpoch.Load() != epoch {
		// 铺到一半被还原抢先了。还原自己也持锁，理论上到不了这里；留个提醒，
		// 真出现说明锁序出了问题。
		a.log.Warn("分流热重铺与本轮还原交叠，已放弃本轮")
	}
	if after == nil || after == before {
		return nil
	}

	// 最终账本再写一次：与迁移/还原互斥，不会用旧快照覆盖新现场；上一次写盘
	// 失败（netcfg 层只留了预写的超集）时这一写正好把它修正成准确账本。
	if err := SaveSnapshot(a.statePath, snapshotWithSplit(snap, after)); err != nil {
		a.log.Error("热重铺后的分流账本写盘失败，崩溃自愈可能漏清新铺的路由", "err", err)
	}
	return after
}

// snapshotWithSplit 只替换账本字段，接管现场其余字段原样保留。
func snapshotWithSplit(snap Snapshot, own *splitOwnership) Snapshot {
	snap.Split = own
	return snap
}

// commitHotSplitLedger 把热重铺的账本同步进内存快照。
//
// 必须在放掉 netTxnMu 之后做：锁序要求持锁时不拿 a.mu。同步前核对快照身份 ——
// 这段窗口里可能刚完成一次出口迁移，a.snapshot 已经换了网卡，再把账本写回去
// 会把它钉在旧接口上。
func (a *App) commitHotSplitLedger(snap Snapshot, own *splitOwnership) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.snapshot.DefaultIfIndex != snap.DefaultIfIndex ||
		a.snapshot.DefaultGateway != snap.DefaultGateway {
		return
	}
	a.snapshot.Split = own
}

// stillRunning 是 hotApplyRouteTable 在持锁后复查运行状态的入口。
func (a *App) stillRunning() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.running
}

// watchHealth 在接管网络后确认「真的能出去」，失败就自动回退。
//
// 为什么必须有这一步 —— 实测踩过一次：隧道建好了、/1 路由也正确挂上了，但出口的
// DNS 查不通（那次拿 WSL 当服务端，出口等于本机宽带，8.8.8.8 压根连不上）。
// 结果用户面对的是一台「显示已连接、却什么都打不开、还没有任何提示」的机器。
// 宁可明确报「连不上」并把网络还原，也不要留下这种状态。
func (a *App) watchHealth(ctx context.Context) {
	// 等隧道真正建立，而不是固定睡 3 秒：TLS 握手 + HELLO_ACK 在丢包链路上可能超过
	// 3 秒（实测晚高峰能到 7 秒），固定睡眠会把一条好隧道误判成连接失败。
	a.mu.Lock()
	tl := a.tunnel
	a.mu.Unlock()
	if tl == nil {
		return
	}
	deadline := time.Now().Add(30 * time.Second)
	for !tl.Stats.Connected.Load() {
		if ctx.Err() != nil {
			return
		}
		if time.Now().After(deadline) {
			// 等不到握手就是连接失败。此时网络已经被接管（路由指向隧道），必须还原 ——
			// 直接返回会把用户留在一个「隧道没通、路由还指着隧道」的断网状态里。
			a.log.Error("等待隧道建立超时，判定连接失败并还原网络", "waited", 30*time.Second)
			a.mu.Lock()
			a.lastError = "隧道 30 秒内未建立"
			a.mu.Unlock()
			if derr := a.Disconnect(); derr != nil {
				a.log.Error("还原网络失败，状态文件已保留，下次启动会重试", "err", derr)
			}
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
	}

	// 握手成功后再给路由与 DNS 一点落定时间
	select {
	case <-ctx.Done():
		return
	case <-time.After(1500 * time.Millisecond):
	}

	// 探测参数已在 Apply 前预置；隧道通了再确认自建探针真的可用（不可用则回退）
	// 并刷新 NLA。放在自检之前，任务栏图标能早一轮恢复。
	if ctx.Err() == nil {
		a.applyNCSIProbe(ctx)
	}

	// 自检失败要重试：链路抖一下不该直接拆掉一条本来能用的隧道。
	// 但整个自检要有总预算 —— 等握手 30s + 3 轮 × (2 DNS × 2 域名 × 12s) 最坏能拖到
	// 两分多钟，用户点完连接等两分钟才看到失败是不可接受的。
	healthDeadline := time.Now().Add(60 * time.Second)
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		if time.Now().After(healthDeadline) {
			err = errors.New("自检总预算（60 秒）耗尽")
			break
		}
		err = a.healthCheck(ctx)
		if err == nil {
			a.log.Info("出网自检通过")
			return
		}
		if ctx.Err() != nil {
			return
		}
		if attempt < 3 {
			a.log.Warn("出网自检失败，稍后重试", "attempt", attempt, "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
	}

	a.log.Error("出网自检失败，自动断开并还原网络", connLogAttrs(err, nil)...)
	a.mu.Lock()
	a.lastError = "出网自检失败：" + err.Error()
	a.mu.Unlock()

	if derr := a.Disconnect(); derr != nil {
		a.log.Error("自检失败后还原网络也失败，状态文件已保留，下次启动会重试", "err", derr)
	}
}

// applyNCSIProbe 在隧道通后确认预置的自建探针真的可用，不可用则回退。
//
// 参数本身已在 connectSlow 里、网络 Apply 之前预置（见那里的注释）：NCSI 的
// 首次主动探测由接管网络触发，等握手成功后再改就已经晚了。
// 这里不重启 NlaSvc：实测 NCSI 的 ActiveHttpProbeSucceeded 事件后约 0.1 秒
// NLA 就自然更新为 Internet；在首次探测尚未完成时重启服务反而会漏掉通知，
// 让任务栏等约 30 秒的陈旧阈值。
//
// 预置后发现探针不可用（旧服务端没有它、80 被占用）就回退为系统原探测设置，
// 不能把一个不可达的目标留在注册表里，也不能关掉主动探测——微软明确要求
// 活动探测开启，关掉只会让 Windows 没有判定依据。
//
// 拿 netTxnMu 是为了和断开还原串行：否则用户点断开的瞬间这里可能刚写进去，
// 还原已经跑完，注册表就停在了一个指向已拆隧道的值上 —— 而断开成功会删掉
// state.json，那份原值就再也找不回来了。
//
// 拿锁后再看一次 ctx：断开流程是「先 cancel、再拿锁还原」，所以这里只要能拿到
// 锁且 ctx 已取消，就说明还原已经做过了，不能再写。
func (a *App) applyNCSIProbe(ctx context.Context) {
	a.mu.Lock()
	snap, cfg := a.snapshot, a.cfg
	a.mu.Unlock()

	target, ok := ncsiProbeTarget(cfg.Gateway)
	if !ok || !snap.NCSIProbeHostArmed {
		return
	}

	netTxnMu.Lock()
	defer netTxnMu.Unlock()
	if ctx.Err() != nil {
		return
	}

	// 刚连上时路由/网关可能还在收敛。探针检查多给两次机会，避免一次瞬时失败
	// 就把预置的探针误判为不可用而回退到原设置。
	reachable := false
	for attempt := 1; attempt <= 3; attempt++ {
		if ncsiProbeReachable(cfg.Gateway) {
			reachable = true
			break
		}
		if attempt < 3 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
	if !reachable {
		// 预置可能已经把系统探测指到网关；探针不可用时必须回退，不能把一个
		// 不可达的目标留在注册表里，那会让任务栏稳定显示小地球。
		if err := rollbackNCSIProbe(snap); err != nil {
			a.log.Warn("还原系统 Internet 探测参数失败", "err", err)
		}
		a.log.Warn("隧道内 NCSI 探针暂不可达，已还原系统原 Internet 探测设置")
		return
	}
	if err := installNCSIProbe(target, snap); err != nil {
		a.log.Warn("设置系统 Internet 探测参数失败（任务栏可能显示小地球）", "err", err)
		return
	}
	a.log.Info("系统 Internet 探测已切到隧道网关")
}

// 长期运行时的出网自检参数。用 var 而不是 const：测试要把节奏压到毫秒级。
var (
	// healthProbeInterval 是自检间隔。
	//
	// 2 分钟：自检第一优先打隧道网关上的自建 HTTP 探针（几十字节、不经外部公网），
	// 开销可以忽略，所以可以放心加密。配合 healthProbeFailLimit=3，数据面真失效时
	// 最晚约 6 分钟自愈重建（原来 10 分钟 × 3 = 最长半小时）。
	healthProbeInterval = 2 * time.Minute
	// healthProbeFailLimit 是连续失败多少次才动手。
	//
	// 3 次（间隔 2 分钟）：偶发链路抖动或单轮丢包不会被当成故障，连续三轮（覆盖
	// 至少 4~6 分钟）都不通才说明数据面真的不动了，触发断开重建。
	healthProbeFailLimit = 3
	// healthProbeTimeout 是周期自检的外层预算。healthCheck 自己还有更紧的
	// healthCheckBudget（55 秒）封顶，这里只是给 ctx 兜底，防止某层实现卡死。
	healthProbeTimeout = 90 * time.Second

	// healthProbe 抽成变量只为测试注入。
	healthProbe = func(a *App, ctx context.Context) error { return a.healthCheck(ctx) }
	// healthRebuildHook 是测试注入点；生产为 nil，走下面的完整重建。
	healthRebuildHook func(*App)
)

// healthRebuild 是连续自检失败后的动作：断开再连，和用户手动点一次「断开/连接」相同。
// 不直接关隧道而走 App 的完整流程，是为了把路由、DNS、网卡一起重建 ——
// 这些恰恰是「隧道显示已连接却上不了网」最常见的坏掉的一层。
//
// 写成函数而不是包级变量：var 初始化会引用 Connect，而 Connect 的方法链又会回到
// watchHealthLoop，Go 会判成初始化循环。
func healthRebuild(a *App) error {
	if healthRebuildHook != nil {
		healthRebuildHook(a)
		return nil
	}
	return rebuildTunnel(a.Disconnect, a.Connect)
}

// rebuildTunnel 先断开再连接。断开失败（网络没还原干净）时不再 Connect：
// Connect 在待还原状态下会被拒绝，而且它之前的 Capture 会把半接管现场写盘、
// 覆盖待恢复依据。抽成函数只为让这条规则可单测。
func rebuildTunnel(disconnect, connect func() error) error {
	if err := disconnect(); err != nil {
		return fmt.Errorf("重建前断开失败（网络未还原，等重试恢复）: %w", err)
	}
	return connect()
}

// watchHealthLoop 在长期运行中周期性确认「真的还能出去」。
//
// watchHealth 只在连接建立时跑一次。之后如果系统路由/DNS 被外力改掉，或者数据面
// 悄悄失效（成员槽半死、服务端转发卡住），面板会一直显示已连接，等到用户发现
// 「用着用着没网」时，日志里没有任何对应的一刻，只能靠定期重建兜着。
//
// 这里每 10 分钟做一次真实的端到端探测（隧道内 TCP + 隧道 DNS + 经隧道出口的
// 公网 HTTP），失败写进日志；连续 3 次失败才主动重建，避免链路抖动被当成故障。
func (a *App) watchHealthLoop(ctx context.Context) {
	ticker := time.NewTicker(healthProbeInterval)
	defer ticker.Stop()
	fails := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if ctx.Err() != nil {
			return
		}
		pctx, cancel := context.WithTimeout(ctx, healthProbeTimeout)
		err := healthProbe(a, pctx)
		cancel()
		if err == nil {
			if fails > 0 {
				a.log.Info("出网自检恢复正常", "before_fails", fails)
			}
			fails = 0
			continue
		}
		fails++
		if fails < healthProbeFailLimit {
			// 带原因：只报「自检失败」的话，下次看日志分不清是隧道内不通还是 DNS 坏了。
			a.log.Warn("出网自检失败（数据面可能已失效）",
				append([]any{"fails", fails}, connLogAttrs(err, nil)...)...)
			continue
		}
		a.log.Warn(fmt.Sprintf("出网自检连续 %d 次失败，主动重建连接", fails),
			connLogAttrs(err, nil)...)
		fails = 0
		if rerr := healthRebuild(a); rerr != nil {
			a.log.Warn("主动重建未完成，交给自动重连守护接着处理",
				connLogAttrs(rerr, nil)...)
		}
	}
}

// probeServer 只做一次 TLS 握手，用来确认「服务端可达且证书可信」。
//
// 它存在的意义是保住顺序：连不上服务端时，一点都不要碰用户的网络。
// 邀请码由调用方传进来 —— 这个方法在锁外跑，不能去读 a.inv。
func (a *App) probeServer(inv pki.Invite, ctx context.Context) error {
	tlsCfg, err := pki.ClientTLSConfig(inv)
	if err != nil {
		return err
	}
	// 超时完全交给调用方的 ctx，这里不再压一层更短的硬编码。
	//
	// 原来 dial 写死 8 秒、握手写死 10 秒，结果外面把探测预算从 12 秒放宽到 30 秒毫无
	// 作用：先到的仍是那 8 秒，报错也仍是 dial i/o timeout（Dialer.Timeout 报 i/o timeout，
	// context 超时报 context deadline exceeded —— 看错误文案就能分辨是谁掐的）。
	d := net.Dialer{}
	raw, err := d.DialContext(ctx, "tcp", inv.Server)
	if err != nil {
		// 只返回原因，不拼地址：调用方会加上「连接服务端失败」，状态栏也已经显示
		// 服务端地址了。带上地址这条日志就超出一行，界面里折成两截，还得靠缩进
		// 区分续行 —— 一行能说完的事别拆成两行。
		return fmt.Errorf("%s", humanReason(err))
	}
	defer raw.Close()

	conn := tls.Client(raw, tlsCfg)
	if err := conn.HandshakeContext(ctx); err != nil {
		if reason := connBrokenReason(err); reason != "" {
			return fmt.Errorf("TLS 握手失败：%s", reason)
		}
		return fmt.Errorf("TLS 握手失败（证书或网络问题）: %w", err)
	}
	return nil
}

// 健康自检的三层探针。抽成变量只为测试注入：真实实现分别走隧道、DNS、公网 HTTP。
var (
	controlProbe = func(ctx context.Context, addr string, timeout time.Duration) error {
		return probeTCP(ctx, addr, timeout)
	}
	dnsProbe    = probeTunnelDNS
	publicProbe = probeTunnelHTTP
)

// probeDomains 是 DNS 自检的域名。两个而不是一个：单个域名被过滤/故障时不该
// 把一条好隧道判成坏。
var probeDomains = []string{"www.baidu.com", "www.qq.com"}

// healthCheckBudget 是单次三层自检的总预算。
//
// 必须小于 watchHealth 的 60 秒：连接建立时那次自检如果拖过 60 秒，用户点完
// 连接要等一分多钟才看到失败。层内超时各自生效，这个只做总封顶。
var healthCheckBudget = 55 * time.Second

// publicProbeURLs 是公网数据面自检的外部兜底目标（隧道网关探针不可用时才用到）。
// 任一收到响应即算通过 —— 目标本身返回 3xx 也算，这一层只证明「业务包出得去、回得来」。
//
// 必须是「一定走隧道」且在当前云服线路上可达的境外目标。客户端装了国内分流（国内网段
// 直连、其余走隧道），探测目标解析到国内 IP 就会绕过隧道直连宽带，等于没测。
// 1.1.1.1 是固定境外 IP 不命中分流表，证书带 IP SAN；github.com 在当前香港线路上实测
// 可达。之前放的是 www.google.com —— 该机房到 Google 路由黑洞、必定超时，一旦 1.1.1.1
// 抖一下去试它就白等 12 秒再失败，连续三次就会把好好的隧道误拆重连。
var publicProbeURLs = []string{"https://1.1.1.1/", "https://github.com/"}

// tunnelProbePath 是服务端 NCSI 自建探针路径（监听在隧道网关 80 端口，INPUT 已放行）。
// 探测它一定走隧道、只走几毫秒、不依赖外部公网可用性，也不会因为某个公网网站故障
// 而误判隧道死亡。
const tunnelProbePath = "/connecttest.txt"

// publicProbeClient 走隧道直连，显式关掉系统代理：探测的是隧道出口，
// 不能被 HTTP_PROXY 之类劫到别的路径上；也不复用连接，避免把探测连接挂在池里。
var publicProbeClient = &http.Client{
	Timeout: 12 * time.Second,
	Transport: &http.Transport{
		Proxy:             nil,
		DisableKeepAlives: true,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// healthCheck 分三层验证「真的还能出去」：
//
//  1. 控制面：隧道内服务端监听端口可达。走隧道，不经过服务端 NAT。
//  2. DNS：下发的 DNS 能解析。
//  3. 数据面：经隧道出口做一次真实 HTTP 请求能拿到响应。
//
// 前两层都过、第三层失败是真实存在的故障形态：服务端 NAT 规则没了、上游路由
// 断了，但隧道内端口和 dnsmasq 还好好的 —— 那时界面显示在线，用户却打不开网页。
// 调用方须保证此刻隧道仍在运行；读 a.inv 是安全的（inv 只在断开时换）。
func (a *App) healthCheck(ctx context.Context) error {
	// 总预算封顶：三层各自有超时，叠起来最坏能到 87 秒，必须压在连接自检的
	// 60 秒预算之内，否则用户点完连接要等一分多钟才看到失败。
	hctx, cancel := context.WithTimeout(ctx, healthCheckBudget)
	defer cancel()

	a.mu.Lock()
	inv := a.inv
	cfgDNS := append([]string(nil), a.cfg.DNS...)
	a.mu.Unlock()

	// 第一级超时按跨境链路的实际成本给：隧道内 RTT 就是链路 RTT（晚高峰 250ms
	// 且会重传），5 秒只够 SYN 重传两次，一旦赶上就要误判成「出网自检失败」——
	// 而那条路的代价是把好好的隧道断掉、再还原用户网络。宁宽勿紧。
	// 第一层只验证「隧道内到网关的 TCP 能连通」。优先探测网关 80 端口（NCSI 探针监听处，
	// INPUT 已放行且只跑明文 HTTP）：绝不能拿裸 TCP connect 去怼 mTLS 隧道监听端口
	//（t.inv.Server 的端口），握手不完成就 Close 会让服务端记一条
	// 「TLS 握手失败」WARN——2 分钟一次自检等于给每台节点定时刷假告警。
	// 网关 80 不通时才回退原隧道端口（兼容未开启探针的旧服务端）。
	tunnelAddr := net.JoinHostPort(inv.Gateway, "80")
	if err := controlProbe(hctx, tunnelAddr, 10*time.Second); err != nil {
		altAddr := net.JoinHostPort(inv.Gateway, tunnelPortOf(inv))
		if altErr := controlProbe(hctx, altAddr, 10*time.Second); altErr != nil {
			return fmt.Errorf("隧道内不通（%s）：%s", tunnelAddr, humanReason(err))
		}
	}

	// 必须探测「实际配给系统的 DNS」，不是连接码里那份：接管时 resolveClientDNS
	// 默认把系统 DNS 换成公共解析器（223.5.5.5 等），连接码里的 10.10.0.1 只是
	// 隧道网关。拿 inv.DNS 去测，测的是用户实际不用的那条路 —— 公共 DNS 坏了
	// 自检照样通过，用户却解析不了。
	dnsServers := cfgDNS
	if len(dnsServers) == 0 {
		// 连接还没登记配置（极早的自检）：按连接码算一份，与接管时同源。
		dnsServers = BuildNetConfig(inv).DNS
	}
	if len(dnsServers) == 0 {
		dnsServers = []string{"8.8.8.8"}
	}
	if err := dnsProbe(hctx, dnsServers); err != nil {
		return fmt.Errorf("DNS 解析失败（试过 %d 个服务器 × %d 个域名）：%s",
			len(dnsServers), len(probeDomains), humanReason(err))
	}

	if err := publicProbe(hctx, inv.Gateway); err != nil {
		return fmt.Errorf("公网数据面不通（隧道出口）：%s", humanReason(err))
	}
	return nil
}

// probeTunnelDNS 用下发的 DNS 真解析一次。
//
// 多服务器 × 多域名：只试第一个 DNS + 固定 www.baidu.com 时，单个 DNS 短暂不可用
// 或那个域名恰好被过滤，就会误判成"出网失败"并拆掉一条本来能用的隧道 —— 而拆隧道
// 的代价是断网 + 还原，远比多试几次贵。
func probeTunnelDNS(ctx context.Context, servers []string) error {
	var lastErr error
	for _, srv := range servers {
		for _, domain := range probeDomains {
			resolver := &net.Resolver{
				PreferGo: true,
				Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
					d := net.Dialer{Timeout: 10 * time.Second}
					return d.DialContext(ctx, network, net.JoinHostPort(srv, "53"))
				},
			}
			lookupCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
			_, err := resolver.LookupHost(lookupCtx, domain)
			cancel()
			if err == nil {
				return nil
			}
			lastErr = err
		}
	}
	return lastErr
}

// probeTunnelHTTP 经隧道做真实数据面探测：优先打隧道网关上的自建探针，不通再试
// 公网外部目标（兼容未开启 80 端口探针的旧服务端）。
//
// 控制面 TCP 端口可达 + DNS 能解析，都不代表隧道双向数据面还通。网关探针在隧道内网
// 里，既不消耗公网带宽也不受外部网站可达性影响；只有它也不通、公网兜底也不通时才
// 判定数据面失效。
func probeTunnelHTTP(ctx context.Context, gateway string) error {
	var lastErr error
	if addr, ok := gatewayProbeAddr(gateway); ok {
		if err := probeOneHTTP(ctx, "http://"+addr+tunnelProbePath, 5*time.Second, true); err == nil {
			return nil
		} else {
			lastErr = err
		}
	}
	var pubErr error
	for _, u := range publicProbeURLs {
		if err := probeOneHTTP(ctx, u, 10*time.Second, false); err != nil {
			pubErr = err
			continue
		}
		return nil
	}
	if pubErr != nil {
		return fmt.Errorf("%v（公网兜底也不通: %v）", lastErr, pubErr)
	}
	return lastErr
}

// gatewayProbeAddr 返回网关探针的 host:port：连接码/邀请里的网关通常是纯 IPv4
// （端口默认 80）；显式带端口时尊重端口（供联调与单测使用）。
func gatewayProbeAddr(gateway string) (string, bool) {
	host := strings.TrimSpace(gateway)
	port := "80"
	if h, p, err := net.SplitHostPort(host); err == nil {
		host, port = h, p
	}
	a, err := netip.ParseAddr(host)
	if err != nil || !a.Is4() {
		return "", false
	}
	return net.JoinHostPort(a.Unmap().String(), port), true
}

func probeOneHTTP(ctx context.Context, u string, timeout time.Duration, expectOK bool) error {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := publicProbeClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// 网关探针要求 200；公网外部兜底目标返回非 5xx 也算链路有回包（只证明出得去回得来）。
	if expectOK {
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("网关探针返回 HTTP %d", resp.StatusCode)
		}
	} else if resp.StatusCode >= 500 {
		return fmt.Errorf("返回 HTTP %d", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

// humanReason 把底层错误翻成一个短中文短语。
//
// 往界面上写的错误必须是中文：`connectex: No connection could be made because the
// target machine actively refused it.` 这种原文对用户毫无意义，只会让人以为程序出错。
//
// 兜底也刻意用短词而不是「原因不明（详细错误见调试日志）」：日志区一行只有约 54 个
// 字符宽（中文算两格），长句子会被折成两行，反而更乱。原始错误在日志文件里能查到。
func humanReason(err error) string {
	if err == nil {
		return "连接失败"
	}
	if r := connBrokenReason(err); r != "" {
		return r
	}
	return "连接失败"
}

func probeTCP(ctx context.Context, addr string, timeout time.Duration) error {
	d := net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return conn.Close()
}

func tunnelPortOf(inv pki.Invite) string {
	_, port, err := net.SplitHostPort(inv.Server)
	if err != nil {
		return "62233"
	}
	return port
}

var errRebuildSuperseded = errors.New("设备重建已被后续操作取代")

// rebuildTunnel 只重建仍归自己所有的隧道；失败或被手动操作取代后不再接管网络。
func (a *App) rebuildTunnel(ctx context.Context, source *Tunnel) {
	a.mu.Lock()
	if ctx.Err() != nil || a.tunnel != source || !a.running || a.updating || a.shuttingDown {
		a.mu.Unlock()
		return
	}
	// 设备可在 startTunnel 登记后、Connect 收尾前失效，交给收尾处重试一次。
	if a.connecting {
		a.rebuilding = source
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()
	if err := a.disconnect(source); err != nil {
		if errors.Is(err, errRebuildSuperseded) {
			return
		}
		a.mu.Lock()
		if a.rebuilding == source {
			a.rebuilding = nil
		}
		a.mu.Unlock()
		return
	}
	_ = a.connect(source)
}

// Disconnect 停隧道并把网络还原回去。幂等：没连上时直接返回。
//
// 跟 Connect 互斥：连接进行中点断开会被拒绝 —— 旧版这里存在竞态，断开的还原
// 和新连接并发跑，批量删路由可能把刚加的新路由删掉。
//
// 先把内部状态清干净（界面立刻就能显示「未连接」），再在锁外慢慢还原。
// 整段持锁的话，还原路由那几秒界面是死的。
func (a *App) Disconnect() error { return a.disconnect(nil) }

func (a *App) disconnect(source *Tunnel) error {
	a.mu.Lock()
	if source != nil && (a.tunnel != source || !a.running || a.connecting || a.disconnecting || a.updating || a.shuttingDown) {
		a.mu.Unlock()
		return errRebuildSuperseded
	}
	// 与下面摘除设备同一次持锁，避免检查后误断开新设备。
	a.rebuilding = source
	switch {
	case a.connecting:
		a.mu.Unlock()
		return errors.New("正在连接，请稍候")
	case a.disconnecting:
		a.mu.Unlock()
		// 不能返回 nil：调用方（尤其 ApplyUpdate）会据此认为「网络已经还原干净」，
		// 于是在还原还没跑完时就替换程序 —— 旧进程带着半接管的网络消失、新进程还没
		// 起来，用户直接断网。这与 Connect 在 connecting 时的处理保持一致。
		return errors.New("正在断开，请稍候")
	case !a.running && a.dev == nil:
		// 没有运行中的连接。但上次还原可能失败过（路由/DNS 没撤干净）——
		// 那种时候必须重试，不能因为「看起来没连」就假装成功，否则用户点几次
		// 断开都拿不到真正的结果，网络也永远留着隧道残留。
		pending := a.pendingRestore
		if pending == nil {
			a.mu.Unlock()
			return nil
		}
		a.disconnecting = true
		a.mu.Unlock()

		err := a.restorePending(pending)
		a.mu.Lock()
		a.disconnecting = false
		if err == nil {
			a.pendingRestore = nil
			a.lastError = ""
			a.log.Info("待还原的网络配置已补还原完成")
		} else {
			a.lastError = err.Error()
		}
		a.mu.Unlock()
		return err
	}
	a.disconnecting = true
	cancel, dev, watcher := a.cancel, a.dev, a.watcher
	a.cancel, a.dev, a.tunnel, a.watcher = nil, nil, nil, nil
	a.running = false
	a.mu.Unlock()

	var leftover Snapshot
	var revertErr error
	// 先停 watcher：它可能正在把快照迁移到新出口，停完再取才是终态。
	if watcher != nil {
		watcher.Stop()
		// Stop 已经等 reconcile 退出，这里没有并发。
		//
		// 停完还要看一眼有没有未完成的迁移：那笔 pending 指向的可能是另一张网卡
		// （A→B 失败后用户切到 C 又立刻断开），它的隧道 DNS 和云服绕行路由不在
		// 最终快照里 —— 不在这里清就会一直留在那张网卡上。
		leftover, revertErr = revertPendingFn(watcher)
	}
	a.mu.Lock()
	snap, cfg, noNetCfg := a.snapshot, a.cfg, a.noNetCfg
	a.snapshot, a.cfg = Snapshot{}, NetConfig{}
	a.mu.Unlock()

	// 停掉搬运协程
	if cancel != nil {
		cancel()
	}
	if dev != nil {
		// 给搬运 goroutine 一点时间退出，免得一边还原网络一边往里写包
		time.Sleep(150 * time.Millisecond)
		_ = dev.Close()
	}

	restoreErr := a.restoreNetwork(snap, cfg, noNetCfg)
	err := joinNetworkErrors(restoreErr, revertErr)

	// 主快照已还原干净、但迁移残留没撤掉：磁盘上该留的是那张没撤干净的网卡，
	// 下次启动自愈才能照着它清。写盘在锁外做，别把界面拖住。
	if revertErr != nil && restoreErr == nil && leftover.DefaultGateway != "" {
		if serr := SaveSnapshot(a.statePath, leftover); serr != nil {
			a.log.Warn("待回滚迁移的现场写盘失败（下次启动可能清不掉那张网卡）", "err", serr)
		}
	}

	a.mu.Lock()
	a.disconnecting = false
	if err != nil {
		// 保留现场：下一次 Disconnect 会拿它重试，而不是当成「已经断开」
		p := &pendingRestoreState{snap: snap, cfg: cfg, noNetCfg: noNetCfg}
		if revertErr != nil {
			// 那张网卡上的残留只有这个 watcher 还记得：App 已经把它从运行状态
			// 摘掉了，不留在待还原里就再也没人去撤。
			p.watch = watcher
		}
		a.pendingRestore = p
		a.lastError = err.Error()
	} else {
		a.pendingRestore = nil
	}
	a.mu.Unlock()
	if err == nil {
		a.dropStateFile()
	}
	return err
}

// restorePending 把一笔「还欠一次还原」的现场补做完：先撤未完成迁移留在某张
// 网卡上的残留，再还原主快照。两件都完成才删状态文件 —— 只还原主快照就删的话，
// 那张网卡上的隧道 DNS 还留在系统里，而 App 已经不再记得它。
func (a *App) restorePending(p *pendingRestoreState) error {
	if p.reload {
		snap, exists, err := LoadSnapshot(a.statePath)
		if err != nil {
			if exists {
				return fmt.Errorf("重新读取网络恢复状态失败: %w", err)
			}
			// 文件存在但读不到：现场已经不可用，但网络可能还被接管着。做一次保守还原
			// 给用户一条出路，否则他会永远卡在「请再点一次断开连接」。
			cfg := BuildNetConfig(a.inv)
			if restoreErr := a.restoreNetwork(Snapshot{}, cfg, a.noNetCfg); restoreErr != nil {
				return fmt.Errorf("无法读取恢复状态，保守还原失败: %w", restoreErr)
			}
			// 现场已经保守还原过，文件本身读不到也没有保留价值；删掉（必要时改名隔离），
			// 否则下次启动会再命中同一个门禁，Connect 也可能把半接管现场当成新基线。
			if !a.noNetCfg {
				QuarantineSnapshot(a.statePath)
			}
			return nil
		}
		if !exists {
			return nil
		}
		p.snap, p.cfg, p.noNetCfg, p.reload = snap, BuildNetConfig(a.inv), a.noNetCfg, false
	}
	var revertErr error
	if p.watch != nil {
		_, revertErr = revertPendingFn(p.watch)
	}
	restoreErr := a.restoreNetwork(p.snap, p.cfg, p.noNetCfg)
	err := joinNetworkErrors(restoreErr, revertErr)
	if err == nil {
		a.dropStateFile()
	}
	return err
}

// joinNetworkErrors 合并「主还原」和「迁移回滚」的错误，保持单行文案：
// 两者都失败时用一句话说清，免得 lastError 在状态栏里折行。
func joinNetworkErrors(restoreErr, revertErr error) error {
	if restoreErr == nil {
		return revertErr
	}
	if revertErr == nil {
		return restoreErr
	}
	return fmt.Errorf("%v；另有未完成的出口迁移回滚失败: %w", restoreErr, revertErr)
}

// dropStateFile 只在网络全部还原完成后调用：文件还在就代表还欠一次还原。
func (a *App) dropStateFile() {
	if err := RemoveSnapshot(a.statePath); err != nil {
		a.log.Warn("删除状态文件失败", "err", err)
	}
}

// restoreNetwork 把接管过的网络还回去，但不碰状态文件：文件要等所有待还原
// 现场都清理完（见 restorePending）才能删。失败时调用方负责保留现场以便重试。
func (a *App) restoreNetwork(snap Snapshot, cfg NetConfig, noNetCfg bool) error {
	// 联调模式本来就没动过路由和 DNS，没什么可还原的
	if noNetCfg {
		a.log.Info("已断开")
		return nil
	}
	// 还原是最不能被打断的一件事：它必须拿满锁，并且让还在排队的热重铺
	// 醒来后发现代际已变、主动放弃。
	netTxnMu.Lock()
	defer netTxnMu.Unlock()
	netEpoch.Add(1)

	if err := restoreSnapshotFn(snap, cfg); err != nil {
		// 留着 state.json：下次启动自愈还会再试一次
		return fmt.Errorf("还原网络配置失败: %w", err)
	}
	a.log.Info("已断开")
	return nil
}

// probeTimeout 是探测服务端的预算。probeServer 内部不再压更短的硬编码超时，所以它就是
// 探测的实际上限（见那里的注释：曾经内层 dial 写死 8 秒，把外层的放宽完全架空）。
const probeTimeout = 30 * time.Second

// resolveTimeout 是连接码里写域名时那次解析的上限。放在这里而不是平台文件里，是为了让
// 超时预算的总账在任何平台都算得出来（Windows 专用文件里的常量别处看不见）。
const resolveTimeout = 5 * time.Second

// shutdownWait 是退出时等待「正在进行的连接/断开」收尾的上限。
//
// 要盖住连接流程里最长的三段：probeTimeout、Capture 里那次域名解析（连接码写域名时才会
// 走到），外加接管网络那几秒。留 45 秒而不是贴着 35 秒算，是因为超时的代价不对称：等久了
// 只是关窗慢一点，等漏了则会让退出时网络停在半接管状态 —— 那正是这个常量要防的。
const shutdownWait = 45 * time.Second

// Shutdown 是「退出程序」专用的收尾：等正在进行的连接/断开结束，再走一次还原。
//
// 不能直接复用 Disconnect —— 它在 connecting 时直接返回错误、在 disconnecting 时
// 直接返回 nil，而调用方（托盘退出）拿到返回就会关窗口退进程，于是网络停在半接管
// 状态，用户整机断网直到下次启动。退出这条路上，网络优先于速度。
func (a *App) Shutdown() error {
	a.mu.Lock()
	a.shuttingDown = true
	a.rebuilding = nil
	a.mu.Unlock()
	deadline := time.Now().Add(shutdownWait)
	for time.Now().Before(deadline) {
		a.mu.Lock()
		busy := a.connecting || a.disconnecting
		a.mu.Unlock()
		if !busy {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	return a.Disconnect()
}

type AppStatus struct {
	Running bool
	Online  bool
	// DataPathBroken 表示「控制连接在、但 UDP 数据面已经不通」。
	//
	// 单独一个字段而不是悄悄把 Online 置 false：那会让人以为掉线了，其实只是数据面
	// 坏了。UI 要显示成「数据通道异常」，用户才知道该刷新连接码还是查防火墙。
	DataPathBroken bool
	Connecting     bool
	Disconnecting  bool
	// Updating 表示正在做版本交接。界面上的自动重连和手动连接都要看它：
	// 旧版此时已经让出单实例锁，不能再接管网络。
	Updating  bool
	TunnelIP  string
	Server    string
	RTT       time.Duration
	RxBytes   uint64
	TxBytes   uint64
	LastError string
	// PendingRestore 表示还有一笔网络还原没做完（上次断开失败）。这种状态下
	// Connect 会被拒绝，自动重连守护必须先调 Disconnect 重试还原，否则只会
	// 反复撞在「请再点一次断开连接」的拒绝上。
	PendingRestore bool
}

func (a *App) Status() AppStatus {
	a.mu.Lock()
	defer a.mu.Unlock()

	tunnel := a.tunnel
	connected := tunnel != nil && tunnel.Stats.Connected.Load()
	// UDP 模式下控制走 TCP，光看 Connected 会一直显示在线而业务包早就发不出去了。
	// 数据面不健康时明确报出来，别让它假装正常。
	dataPathBroken := false
	if connected && tunnel != nil {
		if enabled, healthy := tunnel.UDPState(); enabled && !healthy {
			dataPathBroken = true
		}
	}

	st := AppStatus{
		Running:        a.running,
		Online:         connected && !dataPathBroken,
		DataPathBroken: dataPathBroken,
		Connecting:     a.connecting,
		Disconnecting:  a.disconnecting,
		Updating:       a.updating,
		Server:         a.inv.Server,
		TunnelIP:       a.cfg.TunnelIP,
		LastError:      a.lastError,
		PendingRestore: a.pendingRestore != nil,
	}
	if a.tunnel != nil {
		st.RTT = a.tunnel.Stats.RTT()
		st.RxBytes = a.tunnel.Stats.RxBytes.Load()
		st.TxBytes = a.tunnel.Stats.TxBytes.Load()
	}
	return st
}

func (a *App) Invite() pki.Invite {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.inv
}

// UpdateInvite 换一个连接码。source 是给人看的来源描述（文件名或「手动导入」），
// 会跟着「检测到新的连接码」日志一起记录。必须先断开：旧连接码对应的隧道地址和
// 路由要还原干净，否则新旧两套配置会叠在一起。
func (a *App) UpdateInvite(inv pki.Invite, source string) error {
	if err := a.Disconnect(); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.inv = inv
	a.invSource = source
	// 日志随配置文件切会话：pinode.antapp → logs\pinode.log，新会话清空重来
	SwitchLogSession(source)
	return nil
}

// watchRunStats 每 10 分钟记录一次运行状态，供「用着用着没网」定位用。
//
// 只记可能单调上涨的量：goroutine 数、堆内存、上行丢包、累计流量。正常情况下它们
// 应该长期持平（流量除外）；哪一项一直涨，问题就在那一块。
//
// 丢包按原因分开报：一个总数涨上去分不清是网卡读循环跟不上、目标槽是空的、还是
// 某条成员连接的写队列满了 —— 三种原因的修法完全不同。
func (a *App) watchRunStats(ctx context.Context, tun *Tunnel) {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			// 每槽队列深度、流表占用和真实写出量要和丢包放在同一时间轴上，否则单看
			// 某一个数分不清瓶颈在网卡读循环、某条成员连接还是流表。
			// tx_written_mb 含每帧 4 字节帧头，正常时略大于 tx_mb（纯载荷）；丢包多时
			// 两者差距会缩小 —— 丢弃量看 drop_mb，别拿两个总数硬减。UDP 模式下它是
			// 密文长度，口径又不一样。
			cur, peak := tun.SlotDepthReport()
			pendingBytes, queueDrops := tun.SlotPendingReport()
			flowSize, flowMax := 0, 0
			var flowFallbacks, flowReclaimed, flowOverflowDeadSelections uint64
			var flowOverflowed bool
			var flowFallbackSize int
			flowTCP, flowUDP, flowOther := 0, 0, 0
			if ft := tun.FlowSnapshot(); ft != nil {
				st := ft.Stats()
				flowSize, flowMax, flowFallbacks, flowReclaimed = st.Size, st.Max, st.Fallbacks, st.Reclaimed
				flowTCP, flowUDP, flowOther = st.TCPCount, st.UDPCount, st.OtherCount
				flowFallbackSize, flowOverflowed, flowOverflowDeadSelections = st.FallbackSize, st.Overflowed, st.OverflowDeadSelections
			}
			a.log.Info("运行状态",
				"goroutines", runtime.NumGoroutine(),
				"heap_mb", m.HeapAlloc/1024/1024,
				"rx_mb", tun.Stats.RxBytes.Load()/1024/1024,
				"tx_mb", tun.Stats.TxBytes.Load()/1024/1024,
				"tx_queued_mb", tun.Stats.TxQueued.Load()/1024/1024,
				"tx_written_mb", tun.Stats.TxWritten.Load()/1024/1024,
				// 控制连接心跳的往返时延。链路劣化（ECMP 乱序、跨境拥塞）时它会先涨，
				// 而流量和丢包统计可能还是正常的 —— 定期重建关掉之后，这是唯一能提前
				// 看出「通但慢了」的量。
				"rtt_ms", tun.Stats.RTT().Milliseconds(),
				"slot_depth", fmt.Sprint(cur),
				"slot_peak", fmt.Sprint(peak),
				"slot_pending_bytes", fmt.Sprint(pendingBytes),
				"slot_queue_drops", fmt.Sprint(queueDrops),
				// 每槽距上次收到帧的秒数（-1=还没收到过）。故障后翻这行：某条槽的
				// 静默时长一路涨到几百秒，就说明那条成员连接的下行早就死了。
				"slot_silence", fmt.Sprint(tun.SlotSilenceReport()),
				"flow", fmt.Sprintf("%d/%d", flowSize, flowMax),
				"flow_tcp", flowTCP,
				"flow_udp", flowUDP,
				"flow_other", flowOther,
				"flow_fallback", flowFallbacks,
				"flow_fallback_size", flowFallbackSize,
				"flow_overflowed", flowOverflowed,
				"flow_overflow_dead_selections", flowOverflowDeadSelections,
				"flow_reclaim", flowReclaimed)

			// 分类丢弃计数只进 Debug：Pi 节点有 80 多个 peer，上行常态就是满的，
			// 这行会一直显示「槽队列=几万」—— 用户看不懂，也改变不了什么
			// （需求本来就超过管道容量）。真要排障时开 Debug 就能看到。
			dPkt := tun.Drops.PktChFull.Load()
			dEmpty := tun.Drops.EmptySlot.Load()
			dQueue := tun.Drops.SlotQueueFull.Load()
			dMember := tun.Drops.MemberDrop.Load()
			dStale := tun.Drops.StaleBatch.Load()
			if dPkt > 0 || dEmpty > 0 || dQueue > 0 || dMember > 0 || dStale > 0 || tun.Drops.UplinkBytes.Load() > 0 {
				a.log.Debug("丢包统计",
					"drop_pktch", dPkt,
					"drop_empty", dEmpty,
					"drop_queue", dQueue,
					"drop_member", dMember,
					"drop_stale", dStale,
					"drop_mb", tun.Drops.UplinkBytes.Load()/1024/1024)
			}
		}
	}
}

// CurrentInvite 返回当前生效的连接码（未导入时为零值）。给界面比对候选用。
func (a *App) CurrentInvite() pki.Invite {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.inv
}

// CurrentSource 返回当前连接码的来源描述（文件名或「剪贴板粘贴」），日志和列表标注用。
func (a *App) CurrentSource() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.invSource
}

// ---------- 在线更新 ----------

// CheckUpdate 询问更新源。返回 nil 表示已经是最新。
//
// 部分源失败不算错（有备源就是干这个的）；只有全部源都失败才报错。
func (a *App) CheckUpdate(ctx context.Context, quiet bool) (*update.Manifest, error) {
	m, errs := a.checker.Check(ctx)
	if m == nil {
		if len(errs) > 0 && len(errs) == len(a.checker.Sources) {
			// 只给一句结论，不贴原始错误：GitHub 的下载链接是 Azure Blob 带 SAS
			// 签名的 URL，一长串 `?sp=r&sig=...` 对用户毫无意义，还把日志区撑爆。
			// 看 sources 数量就能判断是本地出网还是某个源单独挂了。
			a.log.Warn("更新检查失败（更新源不可达），本次跳过", "sources", len(errs))
			return nil, fmt.Errorf("所有更新源都不可用：%v", errs[0])
		}
		if !quiet {
			// 周期性自动检测成功且无新版本是常态，不写日志——否则几小时就把
			// 有用的连接/错误日志顶出缓冲区。手动检查仍有弹窗反馈。
			a.log.Info("已是最新版本", "version", Version)
		}
		return nil, nil
	}

	// 上次更新后没能健康启动、已经回滚过的版本：跳过，别让旧版反复把它装回去。
	if m.Version == update.FailedVersion() {
		a.log.Warn("跳过已知有问题的版本（上次更新后未能健康启动）", "version", m.Version)
		return nil, nil
	}

	a.log.Info("发现新版本", "current", Version, "latest", m.Version)
	a.mu.Lock()
	a.pending = m
	a.mu.Unlock()
	return m, nil
}

// PendingUpdate 返回最近一次检查到的新版本，没有则为 nil。
func (a *App) PendingUpdate() *update.Manifest {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pending
}

// DownloadUpdate 下载并校验更新包，返回落地路径。
func (a *App) DownloadUpdate(ctx context.Context, m *update.Manifest) (string, error) {
	dir := filepath.Join(RuntimeDir(a.rootDir), "update")
	var lastLog time.Time

	path, err := a.checker.Download(ctx, m, dir, func(done, total int64) {
		// 进度只偶尔记一条，否则几 MB 下来能把日志刷满
		if time.Since(lastLog) < 3*time.Second {
			return
		}
		lastLog = time.Now()
		if total > 0 {
			a.log.Info("下载更新包", "进度", fmt.Sprintf("%.0f%%", float64(done)/float64(total)*100))
		} else {
			a.log.Info("下载更新包", "已下载", done)
		}
	})
	if err != nil {
		a.log.Error("更新包下载失败", "err", err)
		return "", err
	}
	a.log.Info("更新包已下载并通过校验", "file", path)
	return path, nil
}

// ApplyUpdate 断开隧道、还原网络，然后把新版本替换上去。
//
// 顺序不能反：先还原网络再替换文件。旧进程要是带着「接管中」的网络直接消失，
// 用户就卡在断网状态，而新进程还没起来。
//
// 成功返回后调用方必须立刻退出自己 —— 磁盘上的文件名已经被新版占用了。
func (a *App) ApplyUpdate(newExe string) error {
	// 先立起门禁再断开：断开的瞬间 keepConnected 就可能醒来，看到「不在线」就去
	// 重连 —— 而这时候旧版已经准备让出单实例锁了（复审第 4 项）。
	a.mu.Lock()
	a.updating = true
	a.mu.Unlock()

	if err := a.Disconnect(); err != nil {
		a.mu.Lock()
		a.updating = false
		a.mu.Unlock()
		// 还原失败还继续替换的话：旧进程带着半接管的网络消失、新进程还没起来，
		// 用户就直接断网了。宁可这次不更新，让用户手动断开后重试。
		return fmt.Errorf("更新前还原网络失败，已取消更新: %w", err)
	}
	a.log.Info("替换程序并重启", "new", newExe)
	err := update.Apply(newExe)
	if err == nil {
		// 成功返回后调用方必须立刻退出自己；updating 保持 true 直到进程结束。
		return nil
	}
	if errors.Is(err, update.ErrHandoffBlocked) {
		// 新版（或别的实例）已经拿到单实例锁：旧版绝不能回去接管网络，否则两个
		// 进程并发改 DNS/路由。保持 updating，让 Connect 和自动重连都停手，
		// 直到用户关掉这个窗口。
		a.log.Warn("更新交接未确认，且单实例锁已被别的实例持有：本窗口停止接管网络", "err", err)
		return err
	}
	// 新版没起来、锁还在自己手上：恢复可连接状态，用户能继续用旧版。
	a.mu.Lock()
	a.updating = false
	a.mu.Unlock()
	return err
}
