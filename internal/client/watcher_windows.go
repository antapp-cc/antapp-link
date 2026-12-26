//go:build windows

package client

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/windows"
	"golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"
)

// 出口探测与网卡查找的注入点：单测里没有第二张可切换的网卡，也没法让本机
// 默认路由真的变过去，只能伪造一次「出口已变」；同时保证回滚失败的分支
// 不会真去动另一张网卡。
var (
	bestDefaultRouteFn = bestDefaultRoute
	adapterByIndexFn   = adapterByIndex
)

// 迁移路径上的系统入口。单测要构造「旧网卡清理失败」「新出口上已有同形状
// 的用户路由」这两类真机上很难复现的场景，只能替换这些调用。
var (
	existingSplitRoutesFn = existingSplitRoutes
	bestRouteToFn         = bestRouteTo
	setAdapterDNSFn       = setAdapterDNS
	sweepOwnedSplitFn     = sweepOwnedSplitRoutes
	addSplitRouteFn       = func(l winipcfg.LUID, dest netip.Prefix, gw netip.Addr) error {
		return l.AddRoute(dest, gw, splitRouteMetric)
	}
	// 迁移失败后恢复旧云服绕行用。单测里网卡 GUID 是假的，defaultAdapter 查不到
	// 真实网卡，只能替换成桩。
	defaultAdapterFn = defaultAdapter
	addServerRouteFn = func(l winipcfg.LUID, dest netip.Prefix, gw netip.Addr) error {
		return l.AddRoute(dest, gw, 1)
	}
)

func init() {
	// 撤不干净时把 pending 的现场一并交出去：App 会把它落盘，下次启动自愈
	// 还能照着清那张网卡。默认实现读不到 watcher 的 pending。
	revertPendingFn = func(w *sessionWatcher) (Snapshot, error) {
		err := w.revertPending()
		if w.pending != nil {
			return w.pending.recoverySnapshot(), err
		}
		return Snapshot{}, err
	}
}

const (
	// debounce：网络切换时系统会连续吐出一串事件，等安静下来再对账。
	debounce = 700 * time.Millisecond
	// pollInterval：周期兜底对账。实测 NotifyRouteChange2 对 /0 默认路由的
	// 增删不投递事件（其它前缀正常），不能只依赖回调；对账是一次路由表
	// 读取，微秒级，常开无负担。
	pollInterval = 5 * time.Second
)

// sessionWatcher 在连接期间监听系统网络变化，把「跟出口相关的配置」迁移到
// 新出口。这是 WireGuard interfacewatcher/monitorMTU 的同思路实现：
//
// 换 Wi-Fi、插拔网线、路由器重启、睡眠唤醒 —— 这些都会让默认路由换到另一张
// 网卡。如果不迁移：绕行路由指着旧网关（隧道断线后连不回去）、DNS 还写在
// 旧网卡（污染回流）、国内分流随旧接口消失（国内流量挤进隧道）。
// watcher 检测到默认出口变化后，原子地把这三样迁到新网卡，并唤醒隧道重连。
// pendingMigration 是一次「已改到系统上、但还没完全提交」的迁移。
//
// dnsApplied / routeApplied 各自记录关键配置有没有写上：只用一个「整体失败」标志
// 的话，DNS 补上了而绕行还没补，也会被误当成可以提交，然后把出口标记清掉 ——
// 那个配置就再也补不上了。
type pendingMigration struct {
	snap         Snapshot
	dnsApplied   bool
	routeApplied bool

	// old 是这次迁移还没清理干净的旧出口现场。非 nil 表示旧网卡的 DNS/分流/
	// 绕行还有残留：在它清干净之前不能提交新现场，否则旧网卡的原始 DNS 和
	// 路由账本就再没有记录可查了。
	//
	// 三步清理都是幂等的（DNS 写回快照原值、只删账本里的路由、按原下一跳删
	// /32），所以重试整段就是「未完成清单」，不需要逐条记做到哪一步。
	old *Snapshot

	// oldLedgers 是还没清理成功的旧分流账本。old.Split 只是其中一份；热重铺
	// 产生的实时账本可能指向另一张网卡或另一个网关，必须单独记 —— 硬并进 old
	// 会让失败的那一份在重试时被跳过，残留路由从此没有记录可查。
	oldLedgers []*splitOwnership
}

func (p *pendingMigration) recoverySnapshot() Snapshot {
	s := p.snap
	if p.old != nil {
		s.Pending = append(append([]Snapshot(nil), s.Pending...), *p.old)
	}
	s.SplitLedgers = append(append([]*splitOwnership(nil), s.SplitLedgers...), p.oldLedgers...)
	return s
}

type sessionWatcher struct {
	cfg NetConfig
	srv netip.Addr // 云服地址（迁移绕行路由用）

	// update 把迁移后的现场写回 App，让断开还原时用的是最新状态。
	// 返回错误表示落盘失败 —— 那时不能把这次迁移当成已提交。
	update func(Snapshot) error
	// kick 唤醒正在退避的重连循环，不会打断活着的会话。
	kick func()
	// reconnect 只在迁移完整提交后调用：旧出口的会话已不可用，立刻换新路径重拨。
	// 不能拿 kick 兼任：迁移待办每 5 秒重试时也会 kick，反复关会话会让连接永远稳不住。
	reconnect func()

	mu      sync.Mutex
	snap    Snapshot   // 当前生效的接管现场（迁移时更新）
	lastGw  netip.Addr // 上次认定的默认网关（去抖：没变就不动）
	lastIdx uint32     // 上次认定的默认网卡

	// pending 是「配置已经改到系统上、但快照还没写进磁盘」的现场。
	//
	// 有它才能让重试安全：写盘失败后如果走完整迁移流程重新读网卡 DNS，读到的是
	// 已经被我们改成隧道网关的值，会被当成用户原值存进快照 —— 断开时把物理网卡
	// DNS 恢复到一个已经拆掉的隧道地址，用户解析全超时。所以重试只重做没做完的步骤。
	//
	// dnsApplied / routeApplied 记录关键配置各自有没有写上（见 reconcile 的重试分支）：
	// 只用一个「都失败」标志的话，DNS 补上了、绕行还没补，也会被误当成可以提交。
	pending *pendingMigration

	events chan struct{} // 回调 → 对账循环的通知（带缓冲，风暴合并）

	stop   chan struct{}
	done   chan struct{}
	unregs []func() error
}

// startSessionWatcher 注册网络变化回调并开始守护。注册回调只挂 /0 前缀过滤，
// 我们自己写的路由（/1、/32、国内分流）不会触发事件风暴。
func startSessionWatcher(ctx context.Context, snap Snapshot, cfg NetConfig,
	update func(Snapshot) error, kick func(), reconnect func(),
) (*sessionWatcher, error) {
	srv, err := resolveIPv4(cfg.ServerIP)
	if err != nil {
		return nil, err
	}
	w := &sessionWatcher{
		cfg:       cfg,
		srv:       srv,
		update:    update,
		kick:      kick,
		reconnect: reconnect,
		snap:      snap,
		events:    make(chan struct{}, 1),
		stop:      make(chan struct{}),
		done:      make(chan struct{}),
	}
	if gw, err := netip.ParseAddr(snap.DefaultGateway); err == nil {
		w.lastGw = gw
		w.lastIdx = uint32(snap.DefaultIfIndex)
	}

	cbr, err := winipcfg.RegisterRouteChangeCallback(func(_ winipcfg.MibNotificationType, route *winipcfg.MibIPforwardRow2) {
		if route != nil && route.DestinationPrefix.PrefixLength == 0 {
			w.notify()
		}
	})
	if err != nil {
		return nil, fmt.Errorf("注册路由变化回调: %w", err)
	}
	w.unregs = append(w.unregs, cbr.Unregister)

	cbi, err := winipcfg.RegisterInterfaceChangeCallback(func(_ winipcfg.MibNotificationType, row *winipcfg.MibIPInterfaceRow) {
		if row != nil && row.Family == windows.AF_INET {
			w.notify()
		}
	})
	if err != nil {
		for _, u := range w.unregs {
			_ = u()
		}
		return nil, fmt.Errorf("注册接口变化回调: %w", err)
	}
	w.unregs = append(w.unregs, cbi.Unregister)

	// 接管后第一次拿到带所有权记录的现场时立刻落盘：state.json 是在 Apply 之前
	// 写的，那时还不知道实际铺了哪些分流路由。崩溃自愈要靠这份记录才只清自己的，
	// 没有它就退回形态扫描（可能碰到同形态的用户路由）。
	if snap.Split != nil && update != nil {
		if err := update(snap); err != nil {
			logf("路由所有权记录写盘失败（崩溃自愈将退回形态扫描）: %v", err)
		}
	}

	logf("出口守护已启动")
	go w.loop(ctx)
	return w, nil
}

// watcherDebug 决定是否打印每次对账的明细。正常关闭（5 秒一次会刷屏），
// 排障时设 ANTAPP_WATCHER_DEBUG=1 打开。
var watcherDebug = func() bool { return os.Getenv("ANTAPP_WATCHER_DEBUG") != "" }()

// notify 请求一次对账。回调线程里非阻塞发送，事件风暴由 loop 里的防抖合并。
func (w *sessionWatcher) notify() {
	select {
	case w.events <- struct{}{}:
	default:
	}
}

// loop 消费事件并防抖对账。防抖间隔 700ms：网络切换时系统会连续吐出
// 一串路由/接口事件，等它安静下来再动手，避免迁到半截状态上。
//
// 另有 5 秒周期兜底对账：实测本机 NotifyRouteChange2 对 /0 默认路由的
// 增删**不投递事件**（其它前缀正常），不能只依赖回调。对账本身是
// 一次路由表读取，微秒级，常开无负担。
func (w *sessionWatcher) loop(ctx context.Context) {
	defer close(w.done)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.stop:
			return
		case <-w.events:
		case <-ticker.C:
		}
		// 防抖：事件后的安静期内再有新事件就顺延
		timer := time.NewTimer(debounce)
	drain:
		for {
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-w.stop:
				timer.Stop()
				return
			case <-timer.C:
				break drain
			case <-w.events:
				if !timer.Stop() {
					<-timer.C
				}
				timer.Reset(debounce)
			}
		}
		w.reconcile()
	}
}

// reconcile 对账：默认出口没变就什么都不做；变了就原子迁移。
// 出口判定与迁移全程排除隧道接口自己 —— 我们写的 0.0.0.0/1 路由
// 在前缀包含意义上也「通向 0.0.0.0」，不排除就会把隧道当出口。
func (w *sessionWatcher) reconcile() {
	committed := false
	// 成功提交后等 w.mu / netTxnMu 都释放再通知：ReconnectNow 会取消在途建连，
	// 不能在持有网络事务锁时做可能阻塞的收尾工作。pending 补齐提交也走这里。
	defer func() {
		if !committed {
			return
		}
		if w.reconnect != nil {
			w.reconnect()
		} else if w.kick != nil {
			w.kick()
		}
	}()

	w.mu.Lock()
	defer w.mu.Unlock()

	// 和还原/热重铺互斥。用 TryLock：迁移是"出口变了"触发的后台动作，
	// 晚一轮无非是隧道继续走旧出口几秒钟；如果阻塞等，一次正在进行的还原
	// 会把 watcher 卡住，期间再来事件就积压了。
	if !netTxnMu.TryLock() {
		return
	}
	defer netTxnMu.Unlock()

	tunLUID := w.tunLUID()
	gw, ifIndex, err := bestDefaultRouteFn(tunLUID)
	if err != nil || gw.IsUnspecified() {
		return // 眼下没有出口（断网中），等下次事件
	}

	if watcherDebug {
		logf("对账：出口 %s（if %d），上次 %s（if %d）", gw, ifIndex, w.lastGw, w.lastIdx)
	}
	if w.pending == nil && ifIndex == w.lastIdx && gw.Unmap() == w.lastGw {
		return // 出口没变
	}

	// 上一笔迁移留下 pending，而当前出口已经又是另一张网卡了：先把那张网卡上
	// 我们写进去的配置撤干净，再开始新迁移。
	//
	// 不这么做的话：A→B 迁移失败（pending=B）后用户又从 B 切到 C，当前出口不匹配
	// pending 的 B，下面那段 pending 分支会直接跳过，然后按「旧快照 A」迁移到 C ——
	// B 上的隧道 DNS 和云服绕行路由就永远留在那儿了。快速切 Wi-Fi / 热点 / 睡眠唤醒
	// 时很容易撞上。
	if w.pending != nil && (w.pending.snap.DefaultIfIndex != int(ifIndex) ||
		w.pending.snap.DefaultGateway != gw.Unmap().String()) {
		if _, rerr := revertPendingFn(w); rerr != nil {
			// 上一笔迁移没撤干净就不要再往新出口迁：残留会摊在两张网卡上，
			// 现场却只有一份，之后谁也说不清该还原哪一张。
			return
		}
	}

	// 上一次迁移已经把配置改到系统上，只是快照没写进磁盘：这次只补写盘，不重跑迁移。
	//
	// 必须在这里短路：走完整流程会重新读新网卡的 DNS，而它此刻已经是隧道网关，
	// 于是把「我们自己的值」当成用户原值保存下来 —— 断开时物理网卡 DNS 被恢复成
	// 一个不可用的隧道地址，用户表现为解析全超时。
	if w.pending != nil && w.pending.snap.DefaultIfIndex == int(ifIndex) &&
		w.pending.snap.DefaultGateway == gw.Unmap().String() {
		p := w.pending
		newDef, ok, err := adapterByIndexFn(ifIndex)
		if err != nil || !ok {
			return
		}

		// 上一次迁移的旧出口没清干净：先接着清，清不完就不提交 —— 旧账本
		// 还在这笔 pending 里，提交新现场会把唯一的记录冲掉。
		if p.old != nil {
			cerrs, clefts := w.cleanOldExit(*p.old, newDef.key(), false)
			if len(cerrs) > 0 {
				logf("上次迁移的旧出口仍有 %d 处清理未完成（保留待办，不提交新现场）: %v",
					len(cerrs), errors.Join(cerrs...))
				return
			}
			p.old = nil
			p.oldLedgers = append(p.oldLedgers, clefts...)
			logf("上次迁移遗留的旧出口配置已清理完成")
		}
		// 旧快照之外的账本（热重铺那份）cleanOldExit 看不到，单独重试。
		// 一份没清掉就整笔待办留着 —— 它的网卡/网关还记在这里。
		if len(p.oldLedgers) > 0 {
			serrs, sleft := sweepLedgers(p.oldLedgers)
			if len(serrs) > 0 {
				p.oldLedgers = sleft
				logf("上次迁移的旧分流账本仍有 %d 处清理未完成（保留待办，不提交新现场）: %v",
					len(serrs), errors.Join(serrs...))
				return
			}
			p.oldLedgers = nil
			logf("上次迁移遗留的旧分流账本已清理完成")
		}

		// 先补没写完的关键配置。用的是 pending 里那份**第一次捕获的原始现场**，
		// 不是当前网卡上的值（那已经被改成隧道网关了）。
		//
		// 原来这里只补写盘、直接清 pending 提交：DNS 写入失败之后下一轮对账发现
		// 「接口和网关都没变」就返回，于是那一次 DNS 失败永远补不上，状态却显示
		// 迁移完成 —— 隧道一直连不上，而系统里的 DNS 还指着隧道网关。
		if !p.dnsApplied {
			if derr := setAdapterDNSFn(newDef.LUID, w.cfg.DNS); derr != nil {
				logf("补写 DNS 仍失败（保留待修状态）: %v", derr)
				return
			}
			p.dnsApplied = true
			logf("上次迁移漏写的 DNS 已补上")
		}
		if !p.routeApplied && p.snap.ServerNextHop != "" {
			if nextHop, e := netip.ParseAddr(p.snap.ServerNextHop); e == nil {
				if rerr := newDef.LUID.AddRoute(netip.PrefixFrom(w.srv, 32), nextHop, 1); rerr != nil &&
					!errors.Is(rerr, windows.ERROR_OBJECT_ALREADY_EXISTS) {
					logf("补写云服绕行路由仍失败（保留待修状态）: %v", rerr)
					return
				}
			}
			p.routeApplied = true
			logf("上次迁移漏写的云服绕行路由已补上")
		}

		// 配置补齐了，再补写盘；写完才算提交
		if w.update != nil {
			if uerr := w.update(p.snap); uerr != nil {
				logf("迁移现场仍写不进磁盘（%v），保留待提交状态，下次事件再试", uerr)
				return
			}
		}
		w.snap = p.snap
		w.pending = nil
		w.lastGw = gw.Unmap()
		w.lastIdx = ifIndex
		logf("上次迁移的现场已补齐并写入磁盘")
		committed = true
		return
	}

	oldSnap := w.snap

	// 先把新现场完整抓下来，再动旧配置。
	//
	// 顺序反了的话（先拆旧的、再抓新的），中途任何一步失败都会留下「旧配置已删、
	// 新配置没建」的半迁移状态，内存快照和真实系统也对不上。现在抓不到就直接返回，
	// 用户那条本来能用的隧道一点没被动过。
	newDef, ok, err := adapterByIndexFn(ifIndex)
	if err != nil || !ok {
		// 抓不到新网卡也要把旧网卡的 DNS 还原：否则它会一直指着隧道网关，
		// 用户切回那张网卡时解析全超时（这是迁移失败时唯一还有副作用的残留）。
		for _, rerr := range restoreIfacesDNS(oldSnap.Interfaces) {
			logf("迁移中止，还原旧网卡 DNS 未完成: %v", rerr)
		}
		return
	}
	// DNS 原值只认第一次接管时记下的那份。
	//
	// 同一张网卡换出口（笔记本从家里 Wi-Fi 换到公司 Wi-Fi、路由器换了网段）时，
	// 它身上的 DNS 已经是我们写进去的隧道网关 —— 直接读当前值会把「我们自己的值」
	// 当成用户原值存进快照，断开时就把这张网卡的 DNS 永久指到一个已经拆掉的网关，
	// 用户表现为解析全超时。换了网卡才读新网卡的当前值。
	// 认网卡用 GUID 而不是索引：索引会被系统复用，认错网卡就会把上一张的配置
	// 记到新网卡名下。
	var newIface IfaceDNS
	reusedDNS := false
	for _, iface := range oldSnap.Interfaces {
		if iface.ref().sameAdapter(newDef.key()) {
			newIface = iface
			reusedDNS = true
			break
		}
	}
	if !reusedDNS {
		newIface = captureIfaceDNS(newDef)
	}

	// 新现场齐了，才开始拆旧的。清理失败不能只记日志：旧网卡的原始 DNS 和
	// 路由账本只在旧快照里，提交一个只含新出口的快照就等于把它丢了。
	cleanupErrs, cleanupLeftover := w.cleanOldExit(oldSnap, newDef.key(), true)
	if len(cleanupErrs) > 0 {
		logf("迁移时旧出口有 %d 处清理未完成（保留待办，不提交新现场）: %v",
			len(cleanupErrs), errors.Join(cleanupErrs...))
	}

	// 旧绕行撤掉之后，再算新出口到云服该怎么绕。
	//
	// 必须排在这之后：连接期那条云服 /32 绕行还在表里时，最长前缀会命中它，
	// 算出来的下一跳是旧网关（换出口后通常已不可达）。那样装到新网卡上的 /32
	// 指向死路，隧道重拨的流量会被 /1 吸回隧道自己，永久连不上。
	hop, _, err := bestRouteToFn(w.srv, tunLUID)
	if err != nil {
		// 算不出来就把旧绕行原样装回去，别停在「旧绕行已删、新绕行没建」的状态
		if rerr := restoreOldServerRoute(oldSnap, w.srv); rerr != nil {
			logf("迁移中止：算不出到云服 %s 的下一跳: %v（旧绕行未恢复: %v）", w.srv, err, rerr)
		} else {
			logf("迁移中止：算不出到云服 %s 的下一跳: %v（旧绕行已恢复）", w.srv, err)
		}
		return
	}
	serverNextHop := ""
	if !hop.IsUnspecified() && hop.Unmap() != w.srv {
		serverNextHop = hop.Unmap().String()
	}

	// 新出口改写前预写完整恢复超集，写盘失败时不改新出口。
	table := ActiveCNRoutes()
	existing, err := existingSplitRoutesFn(newDef.key(), gw)
	if err != nil {
		// 旧绕行已经在 cleanOldExit 里撤掉了；这里失败必须原样装回去，
		// 否则去云服的包会落进已经断掉的隧道。
		if rerr := restoreOldServerRoute(oldSnap, w.srv); rerr != nil {
			logf("迁移中止：读取新出口路由失败: %v（旧绕行未恢复: %v）", err, rerr)
		} else {
			logf("迁移中止：读取新出口路由失败: %v（旧绕行已恢复）", err)
		}
		return
	}
	snap := newSnapshot(gw.Unmap().String(), int(ifIndex), serverNextHop, w.srv.String(), []IfaceDNS{newIface}, w.cfg)
	// 迁移发生在接管之后，注册表里的探测目标已经是隧道网关；再读一次会把当前值
	// 当成原值记进快照，断开时就还原不回去（探测目标停在已拆的网关上）。
	inheritNCSI(&snap, oldSnap)
	snap.Split = splitLedgerToPersist(newDef.key(), gw, nil, table, existing)
	pending := &pendingMigration{snap: snap, old: &oldSnap, oldLedgers: withoutLedger(cleanupLeftover, oldSnap.Split)}
	if live := currentLiveSplitOwnership(); live != nil && live != oldSnap.Split {
		pending.oldLedgers = append(pending.oldLedgers, live)
	}
	if w.update != nil {
		if err := w.update(pending.recoverySnapshot()); err != nil {
			// 旧绕行已经在 cleanOldExit 里撤掉了，这里失败同样要装回去。
			if rerr := restoreOldServerRoute(oldSnap, w.srv); rerr != nil {
				logf("迁移中止：恢复现场预写失败: %v（旧绕行未恢复: %v）", err, rerr)
			} else {
				logf("迁移中止：恢复现场预写失败: %v（旧绕行已恢复）", err)
			}
			return
		}
	}

	// 4) 新网卡接管：DNS、绕行、国内分流、动态 MTU
	//
	// DNS 和云服绕行是「隧道能不能用」的前提，失败必须算迁移失败 —— 只靠后面的
	// 快照写盘成功就把出口标记提交掉的话，对账发现接口与网关没变就直接返回，
	// 这两个配置永远不会被补修，隧道一直连不上。
	dnsApplied := true
	if err := setAdapterDNSFn(newDef.LUID, w.cfg.DNS); err != nil {
		dnsApplied = false
		logf("迁移 DNS 到 %s 失败（待补修）: %v", newDef.Name, err)
	}
	routeApplied := true
	if serverNextHop != "" {
		if nextHop, err := netip.ParseAddr(serverNextHop); err == nil {
			if rerr := newDef.LUID.AddRoute(netip.PrefixFrom(w.srv, 32), nextHop, 1); rerr != nil &&
				!errors.Is(rerr, windows.ERROR_OBJECT_ALREADY_EXISTS) {
				routeApplied = false
				logf("给新出口加云服绕行路由失败（隧道可能连不上，待补修）: %v", rerr)
			}
		}
	}
	// 迁移和常规接管共用同一套认领规则：新出口上「本来就在」的同形状路由
	// 没有账本证据就不能算自己的，否则断开时会把用户手工建的配置删掉。
	previous := make([]*splitOwnership, 0, 2)
	if oldSnap.Split != nil {
		previous = append(previous, oldSnap.Split)
	}
	if live := currentLiveSplitOwnership(); live != nil && live != oldSnap.Split {
		previous = append(previous, live)
	}
	installed, failed := installSplitRoutes(table, func(p netip.Prefix) error {
		return addSplitRouteFn(newDef.LUID, p, gw)
	}, newDef.key(), gw, previous)

	// 6) 提交现场 + 唤醒隧道立刻重连
	//
	// 只有「旧出口清干净 + 关键配置都写上 + 快照落盘成功」才算提交。任一条件
	// 不满足就保留待提交状态（pending），下一轮事件会重试同一份现场 —— 重试只
	// 补写盘/补配置/补清理，不会重新读网卡 DNS（那已经被我们改过了）。
	snap.Split = newSplitOwnership(newDef.key(), gw, installed)
	setLiveSplitOwnership(snap.Split)
	if !dnsApplied || !routeApplied || len(cleanupErrs) > 0 {
		p := &pendingMigration{snap: snap, dnsApplied: dnsApplied, routeApplied: routeApplied}
		if len(cleanupErrs) > 0 {
			// 旧账本连同旧网卡的原始 DNS 一起留在待办里：这套清理下次对账
			// 还要接着做，现在丢掉就再也没人记得该清哪张网卡。
			p.old = &oldSnap
			// 热重铺那份账本不在 old 里，单独保存，否则重试时会被跳过。
			// old.Split 由 p.old 的重试负责，别重复记在这里。
			p.oldLedgers = withoutLedger(cleanupLeftover, oldSnap.Split)
		}
		w.pending = p
		// 新出口的配置已经改到系统上了，先把这份现场写进磁盘再等旧出口清完：
		// 否则进程在这里被结束，下次启动只能按旧快照自愈，新出口上的 DNS 和
		// 路由就再没有记录可查（复审第 2 项）。
		if w.update != nil {
			if uerr := w.update(p.recoverySnapshot()); uerr != nil {
				logf("迁移待办现场写盘失败（保留待办，下次重试）: %v", uerr)
			}
		}
		logf("网络出口已切换，但迁移事务未完成：保留待提交状态，下次事件继续")
		if w.kick != nil {
			w.kick()
		}
		return
	}
	if w.update != nil {
		if err := w.update(snap); err != nil {
			w.pending = &pendingMigration{snap: snap, dnsApplied: true, routeApplied: true}
			logf("网络出口迁移已生效，但现场写盘失败（%v）：保留待提交状态，下次事件会重试", err)
			if w.kick != nil {
				w.kick()
			}
			return
		}
	}
	w.pending = nil
	w.snap = snap
	w.lastGw = gw.Unmap()
	w.lastIdx = ifIndex
	committed = true
	logf("网络出口变化，已迁移到 %s（网关 %s）%s",
		newDef.Name, gw, migrationNote(failed))
}

// restoreOldServerRoute 把旧出口到云服的 /32 绕行装回去。返回失败原因：
// 「旧绕行已恢复」是日志承诺，不能吞掉错误。
func restoreOldServerRoute(oldSnap Snapshot, srv netip.Addr) error {
	if oldSnap.ServerNextHop == "" || !srv.IsValid() {
		return errors.New("旧快照没有可用的云服下一跳")
	}
	a, ok := defaultAdapterFn(oldSnap)
	if !ok {
		return errors.New("找不到旧出口网卡")
	}
	oh, err := netip.ParseAddr(oldSnap.ServerNextHop)
	if err != nil {
		return fmt.Errorf("旧下一跳地址无效: %w", err)
	}
	err = addServerRouteFn(a.LUID, netip.PrefixFrom(srv, 32), oh)
	if err != nil && !errors.Is(err, windows.ERROR_OBJECT_ALREADY_EXISTS) {
		return fmt.Errorf("恢复旧云服绕行: %w", err)
	}
	return nil
}

// cleanOldExit 把旧出口上的接管痕迹清掉，返回每一处没做成的清理和没清掉的账本。
//
// 三步都幂等：DNS 写回快照里的原值、只删账本里记过的分流、按原下一跳删云服
// /32。失败重试直接整段重跑，不需要逐条记做到哪一步。
//
// keep 是这次迁移的新出口网卡。同一张网卡只换了网关时，它身上的 DNS 必须保持
// 隧道值，不能按旧快照还原。withLive 为 false 时不动进程内的热更新账本 ——
// 重试和回滚时那份账本已经属于新出口了。
func (w *sessionWatcher) cleanOldExit(old Snapshot, keep adapterKey, withLive bool) (errs []error, leftover []*splitOwnership) {
	for _, iface := range old.Interfaces {
		if iface.ref().sameAdapter(keep) {
			continue
		}
		if a, ok, _ := adapterForIface(iface); ok {
			if err := applyIfaceDNS(a.LUID, iface); err != nil {
				errs = append(errs, fmt.Errorf("还原旧网卡 %s 的 DNS: %w", iface.Name, err))
			}
		}
	}

	owns := make([]*splitOwnership, 0, 2)
	if old.Split != nil {
		owns = append(owns, old.Split)
	}
	if withLive {
		if live := currentLiveSplitOwnership(); live != nil && live != old.Split {
			owns = append(owns, live)
		}
	}
	if len(owns) > 0 {
		sweepErrs, failed := sweepLedgers(owns)
		errs = append(errs, sweepErrs...)
		leftover = failed
	} else if gw, err := netip.ParseAddr(old.DefaultGateway); err == nil {
		// 旧快照没有所有权记录时只能按形态扫，可能碰到同形态的用户路由 ——
		// 这是旧版本留下的数据，没有更好的判据。
		if _, serr := sweepSplitRoutes(gw); serr != nil {
			errs = append(errs, fmt.Errorf("按形态清理旧网卡的国内分流: %w", serr))
		}
	}

	if old.ServerNextHop != "" && w.srv.IsValid() {
		if a, ok := defaultAdapter(old); ok {
			if hop, err := netip.ParseAddr(old.ServerNextHop); err == nil {
				if derr := deleteRouteIgnoringMissing(a.LUID, netip.PrefixFrom(w.srv, 32), hop); derr != nil {
					errs = append(errs, fmt.Errorf("撤旧云服绕行路由: %w", derr))
				}
			}
		}
	}
	return errs, leftover
}

// sweepLedgers 逐个清理所有权账本，返回没清掉的那些。失败的那份必须留在待办
// 里：账本一丢，对应网卡上的分流路由就再没有记录可查。
func sweepLedgers(owners []*splitOwnership) (errs []error, leftover []*splitOwnership) {
	for _, own := range owners {
		if own == nil {
			continue
		}
		if _, err := sweepOwnedSplitFn(own); err != nil {
			errs = append(errs, fmt.Errorf("清理旧网卡的国内分流: %w", err))
			leftover = append(leftover, own)
		}
	}
	return errs, leftover
}

// withoutLedger 从待办账本里去掉由 old 快照负责的那份：重试时 cleanOldExit 会
// 再清一次 old.Split，留着它会重复 sweep 同一份账本。
func withoutLedger(ledgers []*splitOwnership, skip *splitOwnership) []*splitOwnership {
	if skip == nil || len(ledgers) == 0 {
		return ledgers
	}
	out := make([]*splitOwnership, 0, len(ledgers))
	for _, l := range ledgers {
		if l != skip {
			out = append(out, l)
		}
	}
	return out
}

// pendingKeep 是待提交新现场对应的网卡标识：重试旧出口清理时跳过同一张网卡
// 的 DNS 还原 —— 它上面现在是隧道 DNS，不能按旧快照改回去。
func pendingKeep(p *pendingMigration) adapterKey {
	if p == nil || len(p.snap.Interfaces) == 0 {
		return adapterKey{}
	}
	r := p.snap.Interfaces[0].ref()
	return adapterKey{GUID: r.GUID, Index: uint32(r.Index), Name: r.Name}
}

// revertPending 把一笔未完成迁移在网卡上留下的配置撤掉。
//
// 用的全是 pending 里记下的原始值：那张网卡的 DNS 原值和绕行下一跳。清理完就不再
// 保留 —— 新迁移会重新记一份。清理失败时**保留** pending 并在日志里报数：以前不管
// 结果一律说「已清理」，用户看到的是假成功，而残留的隧道 DNS 还在那张网卡上。
//
// 调用点两个：reconcile 持 w.mu 时（出口已经换成别的网卡），以及 Disconnect 里
// Stop 之后（那里没有并发，所以不加锁 —— 加了会和 reconcile 的持锁调用死锁）。
func (w *sessionWatcher) revertPending() error {
	p := w.pending
	if p == nil {
		return nil
	}
	var errs []error

	// 迁移事务里没做完的旧出口清理先补上：pending 一撤销，旧网卡的原始 DNS
	// 和路由账本就没有别的记录了。
	if p.old != nil {
		oerrs, olefs := w.cleanOldExit(*p.old, pendingKeep(p), false)
		if len(oerrs) > 0 {
			errs = append(errs, oerrs...)
		} else {
			p.old = nil
			p.oldLedgers = append(p.oldLedgers, olefs...)
		}
	}
	if len(p.oldLedgers) > 0 {
		serrs, sleft := sweepLedgers(p.oldLedgers)
		if len(serrs) > 0 {
			errs = append(errs, serrs...)
			p.oldLedgers = sleft
		} else {
			p.oldLedgers = nil
		}
	}

	// 还原那张网卡记录的 DNS（自动来源会清空设置，见 IfaceDNS.DNSAuto）
	errs = append(errs, restoreIfacesDNS(p.snap.Interfaces)...)

	// 这笔迁移可能已经把国内分流铺上了一部分（失败点通常在 DNS 或绕行路由之后），
	// 一并撤掉；热更新铺的那一版也在这里兜底。
	if p.snap.Split != nil {
		if _, serr := sweepOwnedSplitFn(p.snap.Split); serr != nil {
			errs = append(errs, fmt.Errorf("清理待回滚迁移的国内分流: %w", serr))
		}
	}
	if live := currentLiveSplitOwnership(); live != nil && live != p.snap.Split {
		if _, serr := sweepOwnedSplitFn(live); serr != nil {
			errs = append(errs, fmt.Errorf("清理待回滚迁移的热更新分流: %w", serr))
		} else {
			clearLiveSplitOwnership()
		}
	}

	// 撤掉我们写进去的云服 /32 绕行路由
	if p.snap.ServerNextHop != "" && w.srv.IsValid() {
		if a, ok := defaultAdapter(p.snap); ok {
			if hop, err := netip.ParseAddr(p.snap.ServerNextHop); err == nil {
				if derr := deleteRouteIgnoringMissing(a.LUID, netip.PrefixFrom(w.srv, 32), hop); derr != nil {
					errs = append(errs, fmt.Errorf("撤云服绕行路由: %w", derr))
				}
			}
		}
	}

	if len(errs) > 0 {
		joined := errors.Join(errs...)
		// 不 reject pending：下一轮对账或下一次断开还能再试。这里也绝不能打「已清理」。
		logf("上一笔未完成迁移回滚有 %d 处失败（保留待重试）: %v", len(errs), joined)
		return joined
	}
	w.pending = nil
	clearLiveSplitOwnership()
	logf("上一笔未完成的迁移已回滚（网卡 %d），残留配置已清理", p.snap.DefaultIfIndex)
	return nil
}

func migrationNote(failed int) string {
	if failed == 0 {
		return ""
	}
	return fmt.Sprintf("，%d 条国内分流未迁移（这些网段暂走隧道）", failed)
}

// tunLUID 隧道网卡可能已被系统重建（睡眠唤醒），每次现查；查不到返回 0，
// 动态 MTU 拿着 0 也无害（IPInterface 会失败并静默返回）。
func (w *sessionWatcher) tunLUID() winipcfg.LUID {
	if a, ok, _ := adapterByName(AdapterName); ok {
		return a.LUID
	}
	return 0
}

// Stop 停止守护。先撤回调（不再有新事件），再等在跑的对账结束 ——
// 调用方（Disconnect）之后做的整体还原不会被并发迁移踩到。
func (w *sessionWatcher) Stop() {
	for _, u := range w.unregs {
		_ = u()
	}
	close(w.stop)
	<-w.done
}
