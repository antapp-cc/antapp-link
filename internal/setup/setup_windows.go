//go:build windows

// Package setup 实现 AntApp Link 的安装与卸载：释放程序、建快捷方式、
// 登记到「应用和功能」，并且能被同一份代码反过来卸载干净。
package setup

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/antapp-cc/antapp-link/internal/schtask"
	"github.com/antapp-cc/antapp-link/internal/version"
	"golang.org/x/sys/windows/registry"
)

const (
	AppName       = "AntApp Link"
	AppExeName    = "antapp-link.exe"
	AutostartTask = "AntAppLink"

	// UninstallerName 是卸载器。安装时把安装程序自己复制一份留在这里 ——
	// 用户删掉当初的安装包之后，「应用和功能」和客户端里的卸载入口还得能用。
	//
	// 它住在 %ProgramData% 而不是安装目录：卸载器要删掉整个安装目录，而 Windows
	// 不允许删除正在运行的 exe —— 放在安装目录里必定留个尾巴删不掉。
	UninstallerName = "uninstall.exe"

	// UninstallLinkName 是放在安装目录里的卸载快捷方式。刻意不放客户端托盘的
	// 右键菜单里 —— 那里紧挨着「退出」，而卸载是不可逆的，太容易点错。
	UninstallLinkName = "卸载 AntApp Link.lnk"

	// InviteExt 是连接码文件的专属后缀，双击就能导进客户端。
	// 刻意不用 .conf —— 那个后缀系统里一堆程序都在用，关联过去会打架。
	InviteExt = ".antapp"

	// inviteProgID 是关联用的 ProgID，注册表里靠它把后缀和打开命令连起来。
	inviteProgID = "AntAppLink.Invite"

	uninstallKey = `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\AntApp Link`
)

// Version 是安装器版本号，默认取 internal/version 里的那一个。
//
// 留成 var 是因为 -ldflags -X 只能写包级变量；build.ps1 用同一个 $Version
// 注进客户端、服务端和这里，三处永远一致。
var Version = version.Version

const createNoWindow = 0x08000000

func hiddenProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
}

func runHidden(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = hiddenProcAttr()
	return cmd.Run()
}

// enableAutostart 注册「登录时自动启动」计划任务。参数与客户端的 EnableAutostart
// 逐字一致：同一个任务名，托盘菜单里那个勾选状态才对得上。
func enableAutostart(exe string) error {
	target := exe
	if strings.ContainsAny(exe, " \t") {
		target = `"` + exe + `"`
	}
	if err := runHidden("schtasks", "/create", "/tn", AutostartTask, "/tr", target,
		"/sc", "onlogon", "/delay", "0000:30", "/rl", "highest", "/f"); err != nil {
		return err
	}
	// schtasks 不设运行时限：Windows 默认 72 小时且允许强杀，到点进程直接被结束。
	// 必须紧接着改成无限运行；失败就删掉刚建的任务，不留「有任务但还会被掐掉」
	// 的半配置状态。
	if err := schtask.ApplySettings(); err != nil {
		_ = runHidden("schtasks", "/delete", "/tn", AutostartTask, "/f")
		return fmt.Errorf("设置自启任务运行策略失败: %w", err)
	}
	return nil
}

func runHiddenOutput(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = hiddenProcAttr()
	out, err := cmd.Output()
	return string(out), err
}

type Options struct {
	InstallDir string
	SourceDir  string
	DataDir    string

	// ClientExe/Notices 非空时直接内嵌安装（单文件安装器），不再找 SourceDir。
	ClientExe []byte
	Notices   []byte

	StartMenu bool
	Desktop   bool
	Launch    bool

	// RemoveData 只用于卸载：连 %ProgramData%\AntAppLink 里的连接码和日志一起删。
	RemoveData bool
}

func DefaultOptions() Options {
	self, err := os.Executable()
	srcDir := "."
	if err == nil {
		srcDir = filepath.Dir(self)
	}
	return Options{
		InstallDir: DefaultInstallDir(),
		SourceDir:  srcDir,
		DataDir:    DefaultDataDir(),
		StartMenu:  true,
		Desktop:    true,
		Launch:     true,
	}
}

func DefaultInstallDir() string {
	if pf := os.Getenv("ProgramFiles"); pf != "" {
		return filepath.Join(pf, AppName)
	}
	return `C:\Program Files\` + AppName
}

// DefaultDataDir 是运行时数据目录。配置在 config\、日志在 logs\ ——
// 三个子目录的分工见客户端那边的 paths.go。
func DefaultDataDir() string {
	return filepath.Join(DefaultInstallDir(), "data")
}

// fallbackDataDir 是客户端在安装目录写不进去时会退回的位置，卸载时一并清掉。
func fallbackDataDir() string {
	if pd := os.Getenv("ProgramData"); pd != "" {
		return filepath.Join(pd, "AntAppLink")
	}
	return filepath.Join(os.Getenv("LOCALAPPDATA"), "AntAppLink")
}

// UninstallerDir 是卸载器的落脚处。
//
// 刻意不放在安装目录里：卸载器要删掉整个安装目录，而 Windows 不允许删除正在运行的
// exe —— 放在那儿必定剩下一个 uninstall.exe 删不掉，卸载就永远「不干净」。
func UninstallerDir() string {
	if pd := os.Getenv("ProgramData"); pd != "" {
		return filepath.Join(pd, AppName)
	}
	return filepath.Join(os.Getenv("LOCALAPPDATA"), AppName)
}

// UninstallerPath 是卸载器的完整路径。
func UninstallerPath() string {
	return filepath.Join(UninstallerDir(), UninstallerName)
}

// Installed 从注册表读回已安装的信息。
func Installed() (Options, bool) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, uninstallKey, registry.QUERY_VALUE)
	if err != nil {
		return Options{}, false
	}
	defer k.Close()

	loc, _, err := k.GetStringValue("InstallLocation")
	if err != nil || loc == "" {
		return Options{}, false
	}
	return Options{InstallDir: loc, DataDir: filepath.Join(loc, "data")}, true
}

func Install(opts Options, log func(string)) (retErr error) {
	// 客户端 exe 来源：单文件安装器走内嵌；内嵌为空（测试/旧布局）再找同目录文件
	client := opts.ClientExe
	if client == nil {
		src := filepath.Join(opts.SourceDir, AppExeName)
		b, err := os.ReadFile(src)
		if err != nil {
			return fmt.Errorf("安装包里找不到 %s（它需要和安装程序放在同一个目录）: %w", AppExeName, err)
		}
		client = b
	}

	// 先停掉正在跑的客户端，否则程序文件被占用、覆盖会失败
	log("停止正在运行的客户端")
	stopClient()

	// stopClient 是 taskkill /F 硬停，客户端来不及还原 DNS 和路由，而这些残留会让
	// 用户整机解析不了域名。下面任何一步都可能直接 return，所以在这里兜住所有出口：
	// 中途失败、以及用户选择不立即启动时，都借客户端自己的自愈路径补还原一次。
	// 已经正常拉起客户端的那条路不能补 —— 客户端起来会自己接管网络，再跑一次还原
	// 反而把刚配好的拆掉。
	clientUp := false
	defer func() {
		if !clientUp {
			if err := restoreNetwork(opts, log); err != nil {
				log("网络还原失败，保留恢复资料：" + err.Error())
				// 安装本身已经成功时不把安装判成失败：程序、注册表和快捷方式都已就位，
				// 报成失败会让 UI 要求重试、静默部署返回非零。只有安装也失败才一起报。
				if retErr != nil {
					retErr = errors.Join(retErr, err)
				}
			}
		}
	}()

	log("创建安装目录 " + opts.InstallDir)
	if err := os.MkdirAll(opts.InstallDir, 0o755); err != nil {
		return fmt.Errorf("创建安装目录: %w", err)
	}
	// 连接码放这里。客户端自己也会建，但装完还没启动时 config\ 并不存在 ——
	// 那时想把 .antapp 放进去还得先手动建目录。顺手建一个空的。
	_ = os.MkdirAll(filepath.Join(opts.InstallDir, "config"), 0o755)

	dst := filepath.Join(opts.InstallDir, AppExeName)
	if err := releaseClient(dst, client); err != nil {
		return err
	}
	log("已释放 " + dst)

	if len(opts.Notices) > 0 {
		np := filepath.Join(opts.InstallDir, "README.md")
		if err := os.WriteFile(np, opts.Notices, 0o644); err != nil {
			log("第三方许可写入失败: " + err.Error())
		}
		_ = os.Remove(filepath.Join(opts.InstallDir, "THIRD-PARTY-NOTICES.md")) // 清掉旧名字的遗留
	}

	if err := installUninstaller(log); err != nil {
		return err
	}

	// 卸载入口就放在安装目录里，用户想卸载时翻进来点一下
	uninstLink := filepath.Join(opts.InstallDir, UninstallLinkName)
	if err := createShortcut(uninstLink, UninstallerPath(), opts.InstallDir, "--uninstall"); err != nil {
		log("卸载快捷方式创建失败（仍可从「应用和功能」卸载）：" + err.Error())
	} else {
		log("已创建卸载快捷方式 " + uninstLink)
	}

	if opts.StartMenu {
		if err := createShortcut(startMenuLink(), dst, opts.InstallDir); err != nil {
			log("开始菜单快捷方式创建失败（不影响使用）：" + err.Error())
		} else {
			log("已创建开始菜单快捷方式")
		}
	}
	if opts.Desktop {
		if err := createShortcut(desktopLink(), dst, opts.InstallDir); err != nil {
			log("桌面快捷方式创建失败（不影响使用）：" + err.Error())
		} else {
			log("已创建桌面快捷方式")
		}
	}

	if err := writeUninstallEntry(opts, dst); err != nil {
		return fmt.Errorf("登记卸载信息失败: %w", err)
	}
	log("已登记到「应用和功能」，可从那里卸载")

	if err := registerFileAssoc(dst); err != nil {
		// 关联不上不影响使用，用户仍能在客户端里手动导入
		log("注册 " + InviteExt + " 文件关联失败（不影响使用）：" + err.Error())
	} else {
		log("已关联 " + InviteExt + " 文件，双击连接码就能导入")
	}

	// 装完默认就开机自启；失败不算安装失败，托盘菜单里还能手动勾
	if err := enableAutostart(dst); err != nil {
		log("开机自启设置失败（可在托盘右键菜单里手动勾选）：" + err.Error())
	} else {
		log("已设置开机自启")
	}

	if opts.Launch {
		log("启动客户端")
		if err := exec.Command(dst).Start(); err != nil {
			log("启动失败（可以自己双击快捷方式）：" + err.Error())
		} else {
			clientUp = true
		}
	}
	return nil
}

// releaseClient 把客户端程序写到 dst。
//
// Windows 不允许覆盖正在运行的 exe，但允许给它改名 —— 先把旧文件挪成 .old 再写新
// 文件（与 update.Apply 同一套路），否则遇到杀软短时握着句柄，覆盖会静默失败、
// 装完还是旧版本。
//
// 改名之后 dst 就不存在了，所以写失败必须把 .old 改回原名：否则用户的
// antapp-link.exe 凭空消失、只剩一个 .old，快捷方式、计划任务和 .antapp 关联
// 全都指向一个不存在的文件，而没人会想到去手工改回来。
func releaseClient(dst string, client []byte) error {
	old := dst + ".old"
	_ = os.Remove(old) // 清掉上一次留下的
	// 全新安装时 dst 不存在，改名失败正是预期，忽略即可
	_ = os.Rename(dst, old)

	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, client, 0o755); err != nil {
		return rollbackClient(old, dst, err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		return rollbackClient(old, dst, err)
	}
	_ = os.Remove(old)
	return nil
}

// rollbackClient 写入失败后把旧版本改回原名；回滚也失败时得说清旧版留在哪，
// 因为那时用户手上确实什么都没有了，只能自己进安装目录改名。
func rollbackClient(old, dst string, cause error) error {
	if _, err := os.Stat(old); err != nil {
		return fmt.Errorf("拷贝程序: %w", cause) // 全新安装，没有旧版可回滚
	}
	if err := os.Rename(old, dst); err != nil {
		return fmt.Errorf("拷贝程序失败，且回滚也失败（旧版仍在 %s，可手动改回）: %v / %w", old, err, cause)
	}
	return fmt.Errorf("拷贝程序失败（已回滚）: %w", cause)
}

// restoreNetwork 借客户端自己的 -restore-network 入口还原 DNS 与路由。
//
// taskkill /F 之后客户端来不及自己收尾，而残留的接管路由和 DNS 会让用户整机解析
// 不了域名（DNS 还指着已经消失的隧道网关）。setup 不能直接 import client ——
// client 已经 import 了 setup，只能再拉起一次客户端走它的自愈路径。
//
// 传 -data 安装目录，是因为客户端默认就拿 exe 所在目录当工作根目录，
// config\ 和 data\ 都挂在它下面。
func restoreNetwork(opts Options, log func(string)) error {
	roots := []string{opts.InstallDir}
	if fb := fallbackDataDir(); fb != "" && !strings.EqualFold(fb, opts.InstallDir) {
		roots = append(roots, fb)
	}
	var recoveryRoots []string
	var errs []error
	for _, dir := range roots {
		if _, err := os.Stat(filepath.Join(dir, "data", "state.json")); err == nil {
			recoveryRoots = append(recoveryRoots, dir)
		} else if !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("检查网络恢复状态 %s: %w", dir, err))
		}
	}
	if len(recoveryRoots) == 0 {
		return errors.Join(errs...)
	}
	exe, err := findClientExe(opts.InstallDir)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	// 每个根目录独立尝试：一个失败不能跳过另一个更关键的残留。
	for _, dir := range recoveryRoots {
		log("还原网络配置 " + dir)
		// 客户端 -restore-network 拿不到单实例锁时会直接返回 1（旧进程还没退干净），
		// 那不是还原失败；给进程退出留一点时间再试。
		runErr := runHidden(exe, "-restore-network", "-data", dir)
		for attempt := 0; attempt < 3 && runErr != nil; attempt++ {
			time.Sleep(300 * time.Millisecond)
			runErr = runHidden(exe, "-restore-network", "-data", dir)
		}
		stateFile := filepath.Join(dir, "data", "state.json")
		_, statErr := os.Stat(stateFile)
		stateGone := errors.Is(statErr, os.ErrNotExist)
		switch {
		case runErr == nil && stateGone:
			// 正常收尾。
		case runErr != nil && !stateGone:
			errs = append(errs, fmt.Errorf("网络还原失败（%s），已保留客户端和恢复资料: %w", dir, runErr))
		case runErr != nil && stateGone:
			// 状态文件损坏时客户端会保守还原、清掉现场，但仍返回非零让用户确认。
			// 现场已经不在，按已还原处理，只提示。
			log("客户端报告还原错误但恢复状态已清理，按已还原处理: " + runErr.Error())
		default:
			// 客户端返回成功但现场还在（多半被占用）：留给下一次重试。
			log("恢复状态文件仍存在，下次还原会重试: " + stateFile)
		}
	}
	return errors.Join(errs...)
}

// findClientExe 找可用于 -restore-network 的客户端。安装目录（含更新时的 .old 备份）
// 优先；数据目录里只可能是用户手动放进去的副本 —— 安装器从不往那里放 exe，
// 所以找不到时如实报错，不要让人误以为一定能还原。
func findClientExe(installDir string) (string, error) {
	candidates := []string{
		filepath.Join(installDir, AppExeName),
		filepath.Join(installDir, AppExeName+".old"),
	}
	if fb := fallbackDataDir(); fb != "" && !strings.EqualFold(fb, installDir) {
		candidates = append(candidates,
			filepath.Join(fb, AppExeName),
			filepath.Join(fb, AppExeName+".old"))
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("网络尚需还原，但找不到客户端（查过 %d 个位置）", len(candidates))
}

func Uninstall(opts Options, log func(string)) error {
	log("停止客户端")
	stopClient()

	// 上面是 taskkill /F 硬停，客户端来不及自己还原网络，补一次（见 restoreNetwork）。
	// 还原失败不能中止卸载：否则计划任务、快捷方式、注册表和程序文件全都留着，
	// 用户重试还卡在同一处。先记下来，清理完一起报。
	restoreErr := restoreNetwork(opts, log)

	// 计划任务留着的话，卸载后每次登录还会去启动一个已经不存在的程序
	log("清理开机自启计划任务")
	_ = runHidden("schtasks", "/delete", "/tn", AutostartTask, "/f")

	log("删除快捷方式")
	for _, link := range []string{
		startMenuLink(),
		desktopLink(),
		filepath.Join(opts.InstallDir, UninstallLinkName),
	} {
		if err := os.Remove(link); err == nil {
			log("  已删除 " + link)
		}
	}

	log("删除程序文件")
	if opts.RemoveData {
		// 网络还没还原时保留 data/（里面是 state.json）：下次重试要靠它接着还原。
		dirs := []string{"config", "logs"}
		if restoreErr == nil {
			dirs = append(dirs, "data")
		} else {
			log("  网络未还原，保留 data（含恢复现场）")
		}
		log("  删除 " + strings.Join(dirs, " / "))
		for _, name := range dirs {
			_ = os.RemoveAll(filepath.Join(opts.InstallDir, name))
		}
	} else {
		log("  保留 config / logs / data（连接码、日志与运行状态）")
	}
	// 逐个点名删太容易漏：README.md 是安装时写进去的，却因为安装侧改过名
	// （THIRD-PARTY-NOTICES.md → README.md）而没进删除列表；它留在原地又让
	// 下面的 os.Remove 因目录非空而失败，整个目录就残留了。
	// 安装目录里本来就只该有程序文件，用户数据都在 config/logs/data 子目录，
	// 上面已按 RemoveData 处理过，所以这里把剩下的文件一扫而空。
	if entries, err := os.ReadDir(opts.InstallDir); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			// 网络没还原时留着客户端：下一次卸载/重试要靠它执行 -restore-network。
			if restoreErr != nil && strings.EqualFold(e.Name(), AppExeName) {
				continue
			}
			_ = os.Remove(filepath.Join(opts.InstallDir, e.Name()))
		}
	}
	// 目录非空时会失败，忽略即可 —— 不强行删掉用户自己放进去的东西
	_ = os.Remove(opts.InstallDir)

	log("清理注册表卸载信息")
	if err := registry.DeleteKey(registry.LOCAL_MACHINE, uninstallKey); err != nil {
		log("  删除失败（可能本来就没有）：" + err.Error())
	}

	log("撤销 " + InviteExt + " 文件关联")
	unregisterFileAssoc()

	// 客户端在安装目录写不进去时会把数据退回到这里，顺手一起清掉
	if fb := fallbackDataDir(); opts.RemoveData && fb != "" {
		if restoreErr != nil {
			log("  网络未还原，保留回退数据目录 " + fb)
		} else if _, err := os.Stat(fb); err == nil {
			log("清理回退数据目录 " + fb)
			_ = os.RemoveAll(fb)
		}
	}

	// 卸载器自己住在 %ProgramData%，而此刻跑的是它在临时目录里的副本 ——
	// 所以这块能连卸载器一起删干净。这正是把它搬出安装目录的意义。
	// 网络没还原时不删：用户要重试还原，还得有入口程序。
	if dir := UninstallerDir(); dir != "" {
		if restoreErr != nil {
			log("  网络未还原，保留卸载器目录 " + dir)
		} else {
			log("清理卸载器目录 " + dir)
			if err := os.RemoveAll(dir); err != nil {
				log("  删除失败（重启后可手动清理）：" + err.Error())
			}
		}
	}
	if restoreErr != nil {
		// 卸载本身已经完成，只是网络没还原干净：文案必须和事实一致，不能
		// 让用户以为「什么都没卸载」。
		return fmt.Errorf("卸载已完成，但网络配置未还原；客户端与恢复资料已保留，重试卸载可继续还原: %w", restoreErr)
	}
	return nil
}

// installUninstaller 把安装程序自己复制一份到 %ProgramData%，充当卸载器。
func installUninstaller(log func(string)) error {
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("取安装程序路径: %w", err)
	}
	target := UninstallerPath()
	if strings.EqualFold(self, target) {
		return nil // 已经在目标位置，说明是卸载器在跑
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return fmt.Errorf("创建卸载器目录: %w", err)
	}
	if err := copyFile(self, target); err != nil {
		return fmt.Errorf("释放卸载程序: %w", err)
	}
	log("已释放 " + target)
	return nil
}

// RelaunchFromTempIfNeeded 检查自己是不是在临时目录里跑，不是就切过去。
//
// 卸载要删掉 %ProgramData%\AntApp Link 整个目录，而卸载器自己就住在那里 ——
// Windows 不允许删除正在运行的 exe，直接删必定失败。所以先把自己复制到临时目录、
// 用副本重跑一遍，原进程立刻退出，副本就再没有「自己挡自己的路」这回事。
//
// 返回 true 表示已经切换，调用方必须马上退出（活儿交给副本了）。
func RelaunchFromTempIfNeeded(log func(string)) (bool, error) {
	self, err := os.Executable()
	if err != nil {
		return false, fmt.Errorf("取当前程序路径: %w", err)
	}

	tmp := filepath.Join(os.TempDir(), "antapp-uninstall.exe")
	if strings.EqualFold(self, tmp) {
		// 我就是那个副本。先等原进程退出 —— 它正占着 %ProgramData% 里那个 exe，
		// 不等的话接下来删目录会失败。
		time.Sleep(1200 * time.Millisecond)
		return false, nil
	}

	if err := copyFile(self, tmp); err != nil {
		return false, fmt.Errorf("复制卸载程序到临时目录失败: %w", err)
	}
	// 参数原样带过去（--uninstall、--quiet 之类）
	cmd := exec.Command(tmp, os.Args[1:]...)
	if err := cmd.Start(); err != nil {
		return false, fmt.Errorf("启动临时目录里的卸载程序失败: %w", err)
	}
	log("已切换到临时目录里的副本：" + tmp)
	return true, nil
}

func stopClient() {
	_ = runHidden("taskkill", "/IM", AppExeName, "/F")
	// taskkill 返回后文件句柄未必立刻释放，等一小会儿再动文件
	time.Sleep(600 * time.Millisecond)
}

func copyFile(src, dst string) error {
	raw, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o755); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

func startMenuLink() string {
	base := os.Getenv("ProgramData")
	if base == "" {
		base = `C:\ProgramData`
	}
	return filepath.Join(base, `Microsoft\Windows\Start Menu\Programs`, AppName+".lnk")
}

// 用公共桌面：装在哪个账户下都能看到同一个快捷方式
func desktopLink() string {
	base := os.Getenv("PUBLIC")
	if base == "" {
		base = `C:\Users\Public`
	}
	return filepath.Join(base, "Desktop", AppName+".lnk")
}

func createShortcut(lnkPath, target, workDir string, args ...string) error {
	if err := os.MkdirAll(filepath.Dir(lnkPath), 0o755); err != nil {
		return err
	}
	q := func(s string) string { return strings.ReplaceAll(s, "'", "''") }
	script := fmt.Sprintf(
		`$ws = New-Object -ComObject WScript.Shell; `+
			`$s = $ws.CreateShortcut('%s'); `+
			`$s.TargetPath = '%s'; $s.WorkingDirectory = '%s'; `+
			`$s.Arguments = '%s'; `+
			`$s.IconLocation = '%s,0'; $s.Save()`,
		q(lnkPath), q(target), q(workDir), q(strings.Join(args, " ")), q(target))
	_, err := runHiddenOutput("powershell", "-NoProfile", "-NonInteractive",
		"-ExecutionPolicy", "Bypass", "-Command", script)
	return err
}

// registerFileAssoc 把 .antapp 关联到客户端，双击连接码文件就能导入。
//
// 写 HKCR（也就是 HKLM\Software\Classes），因为装到 Program Files 本来就是
// 全机安装；用 HKCU 的话换个人登录就没了。
func registerFileAssoc(exePath string) error {
	// 后缀 -> ProgID
	extKey, _, err := registry.CreateKey(registry.CLASSES_ROOT, InviteExt, registry.WRITE)
	if err != nil {
		return err
	}
	if err := extKey.SetStringValue("", inviteProgID); err != nil {
		extKey.Close()
		return err
	}
	extKey.Close()

	// ProgID -> 说明、图标、打开命令
	progKey, _, err := registry.CreateKey(registry.CLASSES_ROOT, inviteProgID, registry.WRITE)
	if err != nil {
		return err
	}
	defer progKey.Close()
	if err := progKey.SetStringValue("", "AntApp Link 连接码"); err != nil {
		return err
	}

	iconKey, _, err := registry.CreateKey(registry.CLASSES_ROOT, inviteProgID+`\DefaultIcon`, registry.WRITE)
	if err != nil {
		return err
	}
	// 用 "%s" 而不是 %q：%q 会把 Windows 路径里的反斜杠转义成 \\，
	// 写进注册表就成了无效路径，双击文件根本找不到程序。
	if err := iconKey.SetStringValue("", fmt.Sprintf(`"%s",0`, exePath)); err != nil {
		iconKey.Close()
		return err
	}
	iconKey.Close()

	cmdKey, _, err := registry.CreateKey(registry.CLASSES_ROOT, inviteProgID+`\shell\open\command`, registry.WRITE)
	if err != nil {
		return err
	}
	defer cmdKey.Close()
	// 只传文件路径这一个位置参数，客户端会认出来并导入
	return cmdKey.SetStringValue("", fmt.Sprintf(`"%s" %%1`, exePath))
}

// unregisterFileAssoc 撤销 .antapp 关联。只删自己写的那几个键，
// 后缀键若被别的程序占用就不动它。
func unregisterFileAssoc() {
	_ = registry.DeleteKey(registry.CLASSES_ROOT, inviteProgID+`\shell\open\command`)
	_ = registry.DeleteKey(registry.CLASSES_ROOT, inviteProgID+`\shell\open`)
	_ = registry.DeleteKey(registry.CLASSES_ROOT, inviteProgID+`\shell`)
	_ = registry.DeleteKey(registry.CLASSES_ROOT, inviteProgID+`\DefaultIcon`)
	_ = registry.DeleteKey(registry.CLASSES_ROOT, inviteProgID)

	// 后缀还指向我们才删，免得把别人的关联一起端了
	if k, err := registry.OpenKey(registry.CLASSES_ROOT, InviteExt, registry.QUERY_VALUE); err == nil {
		cur, _, _ := k.GetStringValue("")
		k.Close()
		if strings.EqualFold(cur, inviteProgID) {
			_ = registry.DeleteKey(registry.CLASSES_ROOT, InviteExt)
		}
	}
}

func writeUninstallEntry(opts Options, exePath string) error {
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, uninstallKey, registry.WRITE)
	if err != nil {
		return err
	}
	defer k.Close()

	// 指向 %ProgramData% 里那份卸载器，而不是当前这个安装包 ——
	// 用户很可能早把安装包删了，那样「应用和功能」里的卸载按钮就废了
	uninst := UninstallerPath()

	values := map[string]string{
		"DisplayName":     AppName,
		"DisplayVersion":  Version,
		"Publisher":       "AntApp",
		"InstallLocation": opts.InstallDir,
		"DisplayIcon":     exePath,
		"UninstallString": fmt.Sprintf(`"%s" --uninstall`, uninst),
	}
	for name, v := range values {
		if err := k.SetStringValue(name, v); err != nil {
			return err
		}
	}
	if err := k.SetDWordValue("NoModify", 1); err != nil {
		return err
	}
	return k.SetDWordValue("NoRepair", 1)
}

// SyncUninstallVersion 让「应用和功能」里的版本号跟上实际程序版本。
//
// 在线更新只替换 exe、不经过安装器，而显示版本只在安装时写一次；不在这里补一次，
// 用户会一直看到安装时的旧版本号（设置 > 应用 > 安装的应用）。
//
// 卸载项不存在说明是单文件/绿色运行，直接跳过 —— 不该把便携运行登记进「应用和功能」。
// 只动 DisplayVersion：安装目录、图标、卸载命令由安装器维护，程序被复制到别处运行时
// 也不能顺手改它们，否则卸载会按错误的目录删东西。
func SyncUninstallVersion(version string) error {
	return syncUninstallVersionAt(uninstallKey, version)
}

func syncUninstallVersionAt(keyPath, version string) error {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, keyPath, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return nil
		}
		return err
	}
	defer k.Close()

	if cur, _, err := k.GetStringValue("DisplayVersion"); err == nil && cur == version {
		return nil
	}
	if err := k.SetStringValue("DisplayVersion", version); err != nil {
		return fmt.Errorf("写入卸载项版本号: %w", err)
	}
	return nil
}
