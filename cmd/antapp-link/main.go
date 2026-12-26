// Command antapp-link 是 AntApp Link 的 Windows 客户端。
//
// 默认启动主窗口 + 托盘图标。带参数运行时可以指定连接码，或走前台 / 联调模式方便排查。
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
	"time"

	"github.com/antapp-cc/antapp-link/internal/client"
	"github.com/antapp-cc/antapp-link/internal/pki"
	"github.com/antapp-cc/antapp-link/internal/setup"
	"github.com/antapp-cc/antapp-link/internal/update"
)

// singleInstanceWait 是「疑似撞上自动更新」时等待旧进程释放互斥体的上限。
//
// 旧进程在拉起新版本之后立刻 os.Exit，通常几十毫秒就放手；给足余量，但别让
// 用户双击图标后干等太久。
const singleInstanceWait = 3 * time.Second

// cleanupHealthyWait 是等待「新版确认可用」的上限。
//
// 上一次更新留下的 .old 是新版启动即崩时唯一的回滚物，所以只在隧道真的连上之后
// 才清；到点还没连上就先留着（下次成功更新时 swapExe 会顺手清掉它）。
const cleanupHealthyWait = 2 * time.Minute

// waitHealthyThenCleanup 等隧道连上再清掉上一版的备份。
func waitHealthyThenCleanup(app *client.App) {
	deadline := time.Now().Add(cleanupHealthyWait)
	for time.Now().Before(deadline) {
		if app.Status().Online {
			// 标记写不进去就保留 .old：没有健康证明的版本还得靠它兜底回滚。
			if err := update.MarkHealthy(client.Version); err == nil {
				update.CleanupOldAfterHealthy()
			}
			return
		}
		time.Sleep(time.Second)
	}
}

func main() {
	os.Exit(run())
}

func run() int {
	exited := false
	defer func() {
		if !exited {
			update.LogLifecycle(update.EventProcessExit, "正常返回", nil)
		}
	}()
	// panic 兜底：GUI 程序没有控制台，panic 只会让进程静默消失（事件日志/WER
	// 都不留痕）。把堆栈落到 logs\panic-<时间>.log 再继续崩，行为不变。
	defer func() {
		if r := recover(); r != nil {
			exited = true
			update.LogLifecycle(update.EventProcessExit, "panic", fmt.Errorf("%v", r))
			_ = client.WritePanicLog(defaultRootDir(), r, debug.Stack())
			panic(r)
		}
	}()

	// 更新拉起的新版一旦没走到「界面真的起来了」就退出，旧进程必须收到 failed 才能
	// 恢复运行。兜底放在最前面：单实例检查本身就可能失败，而那条路径以前会让
	// 旧进程一直等到超时。
	//
	// ready 不在这里写：它由 client.RunUI 在主窗口建好之后写；托盘创建失败会降级
	// 使用主窗口并后台重试，不再遮住 ready。已经 ready 的交接是终态，所以正常退出时
	// 下面这个兜底是 no-op，不会把成功改写成失败。
	failureReported := false
	failStartup := func(err error) {
		if failureReported {
			return
		}
		failureReported = true
		update.FailStartup(err)
	}
	defer func() {
		failStartup(errors.New("启动未完成"))
	}()

	var (
		codeArg    = flag.String("c", "", "连接码：单行 antapp:// 或 .antapp 文件路径（双击连接码文件时由系统传入）")
		dataArg    = flag.String("data", defaultRootDir(), "工作根目录（config/、logs/、data/ 都建在它下面）")
		once       = flag.Bool("once", false, "前台连接，不显示界面（Ctrl+C 退出）")
		noNetCfg   = flag.Bool("no-netcfg", false, "只建隧道、只配虚拟网卡，不改路由与 DNS（联调端口转发用）")
		orderTrace = flag.String("order-trace", "",
			"联调用：把每个进出隧道的包（方向/槽位/五元组/seq）记到该文件，用来断言同一内层流不跨外层连接")
		restoreNet = flag.Bool("restore-network", false, "只还原上次残留的网络配置后退出（卸载器调用）")
		showVer    = flag.Bool("version", false, "显示版本")
	)
	flag.Parse()

	if *showVer {
		fmt.Printf("antapp-link %s\n", client.Version)
		return 0
	}

	// 双击 .antapp 连接码文件时，Windows 把文件路径作为位置参数传进来。
	// 它和 -c 是同一件事，只是入口不同。
	inviteArg := *codeArg
	if inviteArg == "" && flag.NArg() > 0 {
		inviteArg = flag.Arg(0)
	}

	rootDir := *dataArg

	// 单实例闸门。桌面快捷方式点几次就起几个进程的话，托盘上会堆一排图标；
	// 更要紧的是几个实例会同时去抢同一块虚拟网卡和同一批路由，把网络搅乱。
	release, first, err := client.SingleInstance()
	if err != nil {
		failStartup(err)
		client.ShowMessage("AntApp Link", "单实例检查失败："+err.Error())
		return 1
	}
	if !first {
		// 自动更新是「旧进程先拉起新版本、自己随后退出」，而互斥体还在旧进程手里。
		// 这时直接认输会让新进程立刻自杀，用户看到的是「更新之后程序自己消失了」。
		// 所以先重试等一会儿，旧进程一放手就由我们接管。
		deadline := time.Now().Add(singleInstanceWait)
		for !first && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
			if r, ok, rerr := client.SingleInstance(); rerr == nil && ok {
				release, first = r, true
			}
		}
	}
	if !first {
		if *restoreNet {
			return 1
		}
		// 已经有实例在跑。如果这次是双击连接码文件进来的，先把码写进 config\，
		// 那个实例会发现文件变了并自动重载 —— 否则用户双击了却什么都没发生。
		if inviteArg != "" {
			importInviteQuietly(rootDir, inviteArg)
		}
		// 更新拉起的新版走到这里等于没接手，旧进程要知道这一点。
		failStartup(errors.New("没有拿到单实例互斥体"))
		client.ActivateExisting()
		return 0
	}

	// 上一版启动留下的 .old 如果对应「从未健康运行过」的新版，恢复旧版。
	//
	// 必须放在拿到单实例锁之后：第一个进程还活着时，用户再双击一次只是「第二个
	// 实例」，不能把正在运行的新版回滚掉 —— 那和真正崩溃完全是两回事。
	if self, serr := os.Executable(); serr == nil {
		rolled, rerr := update.RollbackIfUnhealthyUpdate(self, client.Version)
		if rolled {
			if rerr != nil {
				fmt.Fprintf(os.Stderr, "回滚后失败版本记录写入失败: %v\n", rerr)
			}
			// 磁盘已经恢复旧版。当前进程是被回滚掉的新版：继续运行会让用户误以为
			// 更新成功，而且它会写健康标记、清掉失败版本记录，让旧版下次又把同一个
			// 崩溃版本装回来。直接退出，让用户重新启动旧版。
			client.ShowMessage("AntApp Link",
				"上次更新后的新版本未能正常启动，已自动恢复旧版。\n\n请重新打开程序。")
			return 1
		}
		if rerr != nil {
			fmt.Fprintf(os.Stderr, "回滚上次未健康启动的更新失败: %v\n", rerr)
		}
	}

	// 互斥体要能在交接等待期间让出去、失败后再收回来：新版必须拿到它才写 ready，
	// 而旧进程要等 ready 才退出 —— 谁都不放手就是死锁（见 update/apply_windows.go）。
	var (
		releaseMu sync.Mutex
		releaseFn = release
	)
	releaseInstance := func() {
		releaseMu.Lock()
		defer releaseMu.Unlock()
		if releaseFn != nil {
			releaseFn()
			releaseFn = nil
		}
	}
	reclaimInstance := func() bool {
		releaseMu.Lock()
		defer releaseMu.Unlock()
		if releaseFn != nil {
			return true
		}
		r, ok, ierr := client.SingleInstance()
		if ierr != nil || !ok {
			return false
		}
		releaseFn = r
		return true
	}
	update.SetInstanceHandoffHooks(releaseInstance, reclaimInstance)
	defer releaseInstance()

	dataDir := rootDir
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		failStartup(err)
		client.ShowMessage("AntApp Link", "创建工作目录失败："+err.Error())
		return 1
	}
	// 生命周期日志放在安装目录 logs\ 下，和 client.log 放一起，排查时不用翻两个目录。
	update.SetLifecyclePath(filepath.Join(client.LogsDir(dataDir), "lifecycle.log"))
	update.LogLifecycle(update.EventProcessStart, "启动（exe="+os.Args[0]+"）", nil)

	logger, logs, closeLog, err := client.NewFileLogger(dataDir)
	if err != nil {
		failStartup(err)
		client.ShowMessage("AntApp Link", "初始化日志失败："+err.Error())
		return 1
	}
	defer closeLog()

	// 在线更新只替换 exe、不经过安装器，而「应用和功能」里的显示版本只在安装时写
	// 一次。每次启动对一次账，免得用户一直看到安装时的旧版本号。失败只记日志：
	// 它只影响设置页的显示，不影响程序能不能用。
	if err := setup.SyncUninstallVersion(client.Version); err != nil {
		logger.Warn("更新「应用和功能」中的版本号失败", "err", err)
	}

	if inviteArg != "" {
		if _, err := client.ImportInviteFile(dataDir, inviteArg); err != nil {
			logger.Error("导入连接码失败", "err", err)
			failStartup(err)
			client.ShowMessage("AntApp Link", "导入连接码失败："+err.Error())
			return 1
		}
		logger.Info("已导入连接码文件", "file", filepath.Base(inviteArg))
	}

	// 连接码不在这里加载：App 以「未配置」状态启动，由界面扫描 config\*.antapp
	// 决定用哪个 —— 一个直接用，多个让用户挑，客户端不记录上次连的是哪个。
	inv := pki.Invite{}

	var opts []client.Option
	if *noNetCfg {
		opts = append(opts, client.WithNoNetCfg())
		// 这是说明不是警告：-no-netcfg 只在命令行显式指定时才有，
		// 正常双击启动走不到这里。
		logger.Info("联调模式：只建隧道、只配网卡，不改路由与 DNS")
	}
	if *orderTrace != "" {
		opts = append(opts, client.WithOrderTrace(*orderTrace))
	}
	app := client.NewApp(inv, dataDir, logger, opts...)

	// 上次没干净退出的话，先把网络修回来再谈连接。
	// 联调模式刻意不碰网络，所以连自愈也一并跳过。
	if !*noNetCfg {
		if err := app.HealIfNeeded(); err != nil {
			logger.Warn("自愈未完全成功", "err", err)
			if *restoreNet {
				return 1
			}
		}
	}
	// 卸载器把客户端硬停之后借这个入口还原网络：上面那步自愈已经干完了活，
	// 这里只要在碰隧道之前退出。
	if *restoreNet {
		return 0
	}

	if *once {
		// 命令行一次性模式：config 里必须恰好有一个连接码文件（联调用，不做选择界面）
		cands := client.ListInviteFiles(dataDir)
		if len(cands) != 1 {
			fmt.Fprintf(os.Stderr, "config 里需要恰好一个 .antapp 连接码文件，实际 %d 个\n", len(cands))
			return 1
		}
		inv, err := client.LoadInviteFile(dataDir, cands[0])
		if err != nil {
			fmt.Fprintf(os.Stderr, "读取连接码失败: %v\n", err)
			return 1
		}
		if err := app.UpdateInvite(inv, cands[0]); err != nil {
			fmt.Fprintf(os.Stderr, "连接失败: %v\n", err)
			return 1
		}
		if err := app.Connect(); err != nil {
			fmt.Fprintf(os.Stderr, "连接失败: %v\n", err)
			return 1
		}
		// 隧道真的连上了才清上一版的备份：它是新版启动即崩时唯一的回滚物
		update.CleanupOldAfterHealthy()
		fmt.Println("已连接，Ctrl+C 退出")
		client.WaitForInterrupt()
		_ = app.Disconnect()
		return 0
	}

	// 连不连、连哪个，由界面扫描 config\*.antapp 决定：一个直接连，多个弹窗让用户挑。
	//
	// 交接确认不在这里：RunUI 还要加载图标、创建主窗口，这些失败的话新版根本用不了，
	// 而提前写下的 ready 已经让旧进程放手了。ready 由 RunUI 在主窗口建好之后写。
	// 托盘认领失败不算启动失败，RunUI 会先让主窗口跑起来并在后台补建托盘。
	// 老版本计划任务带着 72 小时运行时限（到点被调度器强杀），升级后第一次启动
	// 顺手修正：只改已有任务，不创建，尊重用户关闭自启的选择。失败只记日志。
	go func() {
		if err := client.MigrateAutostartTask(); err != nil {
			logger.Warn("修正自启任务运行策略失败", "err", err)
		}
	}()
	go waitHealthyThenCleanup(app)
	// 进程稳定跑过观察窗口也算健康：用户可能一直挂着不连隧道，不能因此让
	// 下次启动把新版回滚掉。
	go func() {
		time.Sleep(2 * time.Minute)
		// 标记写不进去就保留 .old：没有健康证明的版本还得靠它兜底回滚。
		if err := update.MarkHealthy(client.Version); err == nil {
			update.CleanupOldAfterHealthy()
		}
	}()
	if err := client.RunUI(app, logs, dataDir); err != nil {
		logger.Error("界面启动失败", "err", err)
		failStartup(err)
		client.ShowMessage("AntApp Link", "界面启动失败："+err.Error())
		return 1
	}
	// 用户正常关闭：新版至少成功运行到主动退出，标记健康，下次启动不回滚。
	if err := update.MarkHealthy(client.Version); err == nil {
		update.CleanupOldAfterHealthy()
	}
	return 0
}

// importInviteQuietly 把连接码文件原样复制进 config\，不做界面反馈。
//
// 用在「客户端已经在跑，用户又双击了一个 .antapp 文件」这条路径上：
// 本进程只负责把文件落到正确位置，正在跑的那个实例会自己发现并弹出让用户确认。
func importInviteQuietly(rootDir, arg string) {
	if _, err := client.ImportInviteFile(rootDir, arg); err != nil {
		client.ShowMessage("AntApp Link", "导入连接码失败："+err.Error())
		return
	}
	client.ShowMessage("AntApp Link",
		"已导入连接码文件。原本没有配置时客户端会自动用它连接；\n已经有多个连接码时，请从托盘菜单的「切换配置文件」里挑。")
}

// defaultRootDir 是客户端的工作根目录：程序自己所在的目录（安装后就是
// C:\Program Files\AntApp Link）。config\、logs\、data\ 三个子目录都挂在它下面。
//
// 目录不可写时（程序被放在只读位置之类的）退回 %ProgramData%\AntAppLink。
func defaultRootDir() string {
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		if err := os.MkdirAll(dir, 0o700); err == nil {
			return dir
		}
	}
	if pd := os.Getenv("ProgramData"); pd != "" {
		return filepath.Join(pd, "AntAppLink")
	}
	return filepath.Join(os.Getenv("LOCALAPPDATA"), "AntAppLink")
}
