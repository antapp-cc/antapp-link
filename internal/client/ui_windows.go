//go:build windows

package client

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
	"github.com/lxn/win"
	"golang.org/x/sys/windows"

	"github.com/antapp-cc/antapp-link/internal/setup"
	"github.com/antapp-cc/antapp-link/internal/update"
)

//go:embed assets/antapp-fill.ico
var appIcon []byte

// 托盘变色版：黑灰=未连接，鲜绿=已连接——用户扫一眼托盘就知道隧道通没通。
// 由 tools/grayico 从 antapp.ico 生成，换 logo 后记得重新生成这两个文件。
//
//go:embed assets/antapp-gray.ico
var appIconGray []byte

//go:embed assets/antapp-green.ico
var appIconGreen []byte

// UI 是主窗口加托盘。托盘用 walk 自带的 NotifyIcon，跟主窗口共用同一个消息循环 ——
// emSetTargetDevice 让多行 Edit 控件不要按窗口宽度折行。
//
// wParam=0 表示「用屏幕 DC」，lParam 非 0 表示「目标宽度只有这么多个字符」——
// 于是控件不再自己折行，超出部分往右延伸，由横向滚动条承担。这正是日志区要的：
// 折行出来的续行会顶格压在时间戳列上。
const emSetTargetDevice = 0x0448

// 界面日志区只保留最近约 56K 字符（约 400 行）：多行 EDIT 默认 65535 字上限，
// 不裁剪的话拉满后 AppendText 会静默失效，界面就不动了。完整历史在日志文件里。
const (
	logMaxLength     = 0x7FFFFFFE // EM_SETLIMITTEXT：把默认 64KB 上限放宽
	logTrimThreshold = 60000      // 超过这么多字符就裁剪
	logTrimKeep      = 56000      // 裁剪后保留最近字符数
)

const (
	trayRetryInitial = time.Second
	trayRetryMax     = 30 * time.Second
)

// 换成独立的托盘库就得处理两个消息循环抢主线程的问题。
//
// 窗口布局照用户已经在 Pi 节点机上用惯的那个 OpenVPN 客户端来：
// 状态行 → 大日志区 → 分配 IP 与版本 → 三个按钮。
type UI struct {
	app       *App
	logs      *LogBuffer
	icon      *walk.Icon
	iconGray  *walk.Icon
	iconGreen *walk.Icon

	mw *walk.MainWindow
	ni *walk.NotifyIcon

	lblState    *walk.Label
	lblCfg      *walk.Label
	lblIP       *walk.Label
	lblTraffic  *walk.Label
	lblVersion  *walk.Label
	txtLog      *walk.TextEdit
	btnPrimary  *walk.PushButton
	btnReconn   *walk.PushButton
	btnPortTest *walk.PushButton
	btnUpdate   *walk.PushButton
	btnHide     *walk.PushButton

	quitting bool
	// shutdownComplete 只在 UI 线程读写：Shutdown 返回并准备销毁窗口时置 true。
	// 在它之前任何 WM_CLOSE（尤其无托盘时用户重复点 X）都必须继续拦住窗口销毁，
	// 否则 main 会在网络还原完成前 os.Exit。
	shutdownComplete bool
	trayHinted       bool
	trayConnected    bool
	trayRetryWait    time.Duration
	wasOnline        bool
	hideAt           time.Time
	logSeq           uint64
	lastLogReset     uint64
	done             chan struct{}
	// wantConnected 记录用户是否期望连接。点「断开连接」后置 false，自动重连守护据此
	// 收手 —— 否则修好「连上又掉没人管」之后会变成「用户点了断开它又自己连回来」。
	wantConnected atomic.Bool
	pending       *update.Manifest

	// adoptBusy 防止切换配置的弹窗重入。
	adoptBusy bool

	// lastLoggedErr 去重：同一条连接错误只在日志里记一次，不每秒刷屏。
	lastLoggedErr string

	// busyOp 非空表示一次连接/断开在跑。只允许 UI 线程读写：
	// 点按钮立刻置上并渲染「连接中/断开中」，操作结束在 Synchronize 里清掉。
	// 值为 "connect" / "disconnect" / "reconnect"。
	busyOp string
}

// RunUI 阻塞运行图形界面，直到用户从托盘菜单退出。
func RunUI(app *App, logs *LogBuffer, rootDir string) error {
	// NlaSvc 停掉时任务栏网络图标会误报「无 Internet」，客户端顺手把它拉起来。
	go keepNlaSvcAlive(app.Log())

	iconPath, err := ensureIconFile(rootDir, "antapp-fill.ico", appIcon)
	if err != nil {
		return err
	}
	icon, err := walk.NewIconFromFile(iconPath)
	if err != nil {
		return fmt.Errorf("加载图标 %s: %w", iconPath, err)
	}
	grayPath, err := ensureIconFile(rootDir, "antapp-gray.ico", appIconGray)
	if err != nil {
		return err
	}
	iconGray, err := walk.NewIconFromFile(grayPath)
	if err != nil {
		return fmt.Errorf("加载灰色图标 %s: %w", grayPath, err)
	}
	greenPath, err := ensureIconFile(rootDir, "antapp-green.ico", appIconGreen)
	if err != nil {
		return err
	}
	iconGreen, err := walk.NewIconFromFile(greenPath)
	if err != nil {
		return fmt.Errorf("加载绿色图标 %s: %w", greenPath, err)
	}

	u := &UI{app: app, logs: logs, icon: icon, iconGray: iconGray, iconGreen: iconGreen, done: make(chan struct{})}
	if err := buildUIThenConfirm(u.build, update.MarkStartupReady, func(err error) {
		app.Log().Warn("写更新交接状态失败，旧进程会把这次更新当作未确认", "err", err)
	}); err != nil {
		return err
	}
	defer close(u.done)
	defer func() {
		disposeTrayIcon(u.ni, u.mw.Handle())
	}()

	u.mw.Run()
	return nil
}

// buildUIThenConfirm 按固定顺序完成「界面初始化 → 交接确认」。
//
// ready 必须等主窗口建好之后才写：窗口建不起来新版随后会退出，提前写下的 ready
// 会让旧进程立刻放手。托盘不算启动前提：explorer 忙时 Shell_NotifyIcon 会失败，
// 主窗口先降级运行并在后台补建托盘。
// 单独抽出来，是因为真实的 walk 界面在测试里起不来，而顺序本身正是要守住的东西。
func buildUIThenConfirm(build func() error, confirm func() error, warn func(error)) error {
	if err := build(); err != nil {
		return err
	}
	if err := confirm(); err != nil && warn != nil {
		warn(err)
	}
	return nil
}

func (u *UI) build() error {
	if err := (MainWindow{
		AssignTo: &u.mw,
		Title:    "AntApp Link",
		Icon:     u.icon,
		// 默认 540x353，跟用户原来那个 OpenVPN 客户端窗口差不多大。
		// MinSize 必须比它小，否则 Windows 会把默认尺寸顶上去。
		MinSize: Size{Width: 480, Height: 300},
		Size:    Size{Width: 540, Height: 353},
		Layout:  VBox{Margins: Margins{Left: 10, Top: 10, Right: 10, Bottom: 10}, Spacing: 8},
		Children: []Widget{
			Composite{
				Layout: HBox{MarginsZero: true},
				Children: []Widget{
					Label{
						AssignTo: &u.lblState,
						Text:     "当前状态: 未连接",
						Font:     Font{PointSize: 10},
					},
					HSpacer{},
					Label{
						AssignTo: &u.lblCfg,
						Text:     "",
						Font:     Font{PointSize: 9},
					},
				},
			},
			TextEdit{
				AssignTo: &u.txtLog,
				ReadOnly: true,
				VScroll:  true,
				Font:     Font{Family: "Consolas", PointSize: 9},
			},
			Composite{
				Layout: HBox{MarginsZero: true},
				Children: []Widget{
					Label{AssignTo: &u.lblIP, Text: "分配 IP: —"},
					HSpacer{},
					Label{AssignTo: &u.lblTraffic, Text: "接收 — / 发送 —"},
					HSpacer{},
					Label{AssignTo: &u.lblVersion, Text: fmt.Sprintf("AntApp Link %s", Version)},
				},
			},
			Composite{
				Layout: HBox{MarginsZero: true, Spacing: 8},
				Children: []Widget{
					PushButton{AssignTo: &u.btnPrimary, Text: "连接", MinSize: Size{Width: 100}, OnClicked: u.onPrimary},
					PushButton{AssignTo: &u.btnReconn, Text: "重新连接", MinSize: Size{Width: 100}, OnClicked: u.onReconnect},
					PushButton{AssignTo: &u.btnPortTest, Text: "Node端口测试", MinSize: Size{Width: 100}, OnClicked: u.onPortTest},
					PushButton{AssignTo: &u.btnUpdate, Text: "立即更新", MinSize: Size{Width: 100}, OnClicked: u.onUpdate},
					HSpacer{},
					PushButton{AssignTo: &u.btnHide, Text: "隐藏", MinSize: Size{Width: 80}, OnClicked: u.onHide},
				},
			},
		},
	}).Create(); err != nil {
		return fmt.Errorf("创建主窗口: %w", err)
	}

	// 日志区显式涂成纯白底 + 纯黑字。
	//
	// 不写的话用的是系统 COLOR_WINDOW：浅色主题下本来就是白，但深色主题 / 高对比度
	// 方案下会变成深灰或别的颜色，日志区肤色就跟着系统跑。这里钉死 #FFFFFF，
	// 和浅色界面保持一致。
	if bg, berr := walk.NewSolidColorBrush(walk.RGB(0xFF, 0xFF, 0xFF)); berr == nil {
		u.txtLog.SetBackground(bg)
	}
	u.txtLog.SetTextColor(walk.RGB(0x00, 0x00, 0x00))
	// 放宽 EDIT 默认 64KB 上限。顺带也是「不折行」生效的一环：没有这一步，
	// 同一个 EDIT 控件在长行上仍会按窗口宽度折（0.4.12/0.4.13 的界面就折了）。
	u.txtLog.SetMaxLength(logMaxLength)

	// 日志区强行单行显示，跟 OpenVPN 一样。
	//
	// 普通 Edit 控件默认按窗口宽度折行，折出来的续行是顶格的 —— 正好压在时间戳那一列
	// 上，一屏文字看着发花。OpenVPN 的做法是压根不折：每条日志一行，超出的往右延伸，
	// 底部一条横向滚动条让需要的人自己拖。
	//
	// 三样缺一不可：WS_HSCROLL（滚动条）、ES_AUTOHSCROLL（滚动而不是折行）、
	// EM_SETTARGETDEVICE(lParam 非 0，明确告诉控件不要按窗口宽度折行)。
	const esAutoHScroll = 0x0080
	logHwnd := u.txtLog.Handle()
	win.SetWindowLong(logHwnd, win.GWL_STYLE,
		win.GetWindowLong(logHwnd, win.GWL_STYLE)|win.WS_HSCROLL|esAutoHScroll)
	win.SetWindowPos(logHwnd, 0, 0, 0, 0, 0,
		win.SWP_FRAMECHANGED|win.SWP_NOMOVE|win.SWP_NOSIZE|win.SWP_NOZORDER)
	u.txtLog.SendMessage(emSetTargetDevice, 0, 1)

	// 有托盘时关窗口只收进托盘，不退出；没有托盘时没有叫回窗口的入口，
	// 走完整退出流程（包括先还原网络）。
	u.mw.Closing().Attach(func(canceled *bool, _ walk.CloseReason) {
		if u.quitting {
			if u.windowCloseBlocked() {
				*canceled = true
			}
			return
		}
		*canceled = true
		if u.ni == nil {
			u.quit()
			return
		}
		u.mw.Hide()
		u.hintTray()
	})

	// 每次打开都居中。不指定位置的话 Windows 按「层叠」摆放，
	// 多开几次就跑偏到屏幕角落了。
	setup.CenterOnScreen(u.mw.Handle())

	// 日志框退出焦点轮转。
	//
	// 窗口被激活时，Windows 把焦点给第一个带 WS_TABSTOP 的控件 —— 只读日志框
	// 拿到焦点就把整片内容画成蓝底。在 VisibleChanged 里 SetFocus 给按钮试过，
	// 没用（会被随后的 SetForegroundWindow 重置）。索性让它根本不参与轮转。
	disableTabStop(u.txtLog.Handle())

	// 窗口宽度变化时按新宽度重排日志（旧行也跟着变）。
	u.txtLog.BoundsChanged().Attach(u.relayoutLog)

	if err := u.buildTray(); err != nil {
		// Windows 启动或 explorer 忙碌时 Shell_NotifyIcon 会失败；等它缓过来是一次
		// 重试就能解决的事，不该拖死整个界面和隧道。
		u.app.Log().Warn("创建托盘图标失败，先显示主窗口并自动重试", "err", err)
		u.btnHide.SetEnabled(false)
		_ = u.mw.SetTitle("AntApp Link（托盘不可用，关闭窗口将退出）")
		u.trayRetryWait = trayRetryInitial
		u.retryTrayLater()
	}

	// 窗口每次重新显示：滚到最后一行，并把焦点给主按钮。
	//
	// 不在这里清选择 —— 同 refresh 里的道理，碰 EM_SETSEL 反而会引入高亮。
	// 焦点给主按钮是因为 Windows 默认把焦点给第一个可聚焦控件（那个只读日志框），
	// 拿不到焦点就不存在「聚焦态高亮」。
	u.mw.VisibleChanged().Attach(func() {
		if !u.mw.Visible() {
			return
		}
		const (
			wmVScroll = 0x0115
			sbBottom  = 7
		)
		u.txtLog.SendMessage(wmVScroll, sbBottom, 0)
		_ = u.btnPrimary.SetFocus()
	})

	// 没有新版本时这个按钮不该占着位置
	u.btnUpdate.SetVisible(false)

	// OpenVPN 式：config 里一个文件就自动连；多个不自动连，
	// 从托盘菜单里点哪个连哪个（客户端不记录上次连的是哪个文件）。
	// 开机自启时网络栈常常还没就绪（DHCP/路由刚起来），首次连接会探测失败——
	// 失败后自动退避重试，而不是把「开机自动连」变成「开机必然失败」。
	if files := ListInviteFiles(u.app.RootDir()); len(files) == 1 {
		name := files[0]
		u.wantConnected.Store(true)
		if u.adoptByName(name) {
			u.app.Log().Info(fmt.Sprintf("已自动连接配置 %s", name))
		}
	} else if len(files) > 1 {
		u.app.Log().Info(fmt.Sprintf("config 里有 %d 个连接码文件：连接哪个请从托盘菜单选择", len(files)))
	}

	// 自动重连守护必须常驻，与此刻有几个配置文件无关：它每轮都看 wantConnected，
	// 没配置或用户主动断开时什么都不做。早先只在「恰好一个文件」时启动，于是
	// 「先导入连接码再连」或「多个文件里挑一个连」的用户，一旦遇到出网自检失败
	// （那会主动 Disconnect，Running 归 false）就再也没人重连了。
	go u.keepConnected()

	go u.refreshLoop()
	go u.autoCheckUpdate()
	go u.watchInvite()
	u.refresh()
	return nil
}

// watchInvite 盯着 config\*.antapp 的内容变化：运行期间用户放进新文件、或改了
// 现有文件的内容，都会在这里被发现。从「没有配置」变成「恰好一个」时自动选用
// 并连接（与启动时一致）；其余情况只提示，让用户从托盘菜单选。
//
// 用户在客户端已经运行时双击一个 .antapp 文件，那个新进程只会把文件复制进 config\
// 然后退出（单实例闸门挡着）。真正的切换得由这条链完成 —— 否则双击看起来毫无反应。
func (u *UI) watchInvite() {
	snapshot := func() map[string]time.Time {
		now := map[string]time.Time{}
		for _, name := range ListInviteFiles(u.app.RootDir()) {
			path := filepath.Join(ConfigDir(u.app.RootDir()), name)
			if st, err := os.Stat(path); err == nil {
				now[name] = st.ModTime()
			}
		}
		return now
	}
	last := snapshot()

	for {
		select {
		case <-u.done:
			return
		case <-time.After(2 * time.Second):
		}

		now := snapshot()
		changed := len(now) != len(last)
		if !changed {
			for name, mod := range now {
				if last[name] != mod {
					changed = true
					break
				}
			}
		}
		if !changed {
			continue
		}
		prev := last
		last = now

		// 从「没有配置」变成「恰好一个」时自动选用并连接，与启动时的行为一致。
		// 原来这里只记一条日志、主按钮始终停在「导入连接码」，用户手动把文件放进
		// config\ 之后会以为没生效，只能绕到托盘菜单去连。
		if len(now) == 1 && len(prev) == 0 {
			for name := range now {
				if u.adoptByName(name) {
					u.app.Log().Info(fmt.Sprintf("已自动连接配置 %s", name))
				}
				break
			}
			continue
		}

		u.app.Log().Info("config 文件夹的连接码有变化；如需切换，请使用托盘菜单的「切换配置文件」")
	}
}

func inviteModTime(path string) time.Time {
	st, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return st.ModTime()
}

func (u *UI) buildTray() error {
	// 上一次 NIM_ADD 成功但后续步骤失败（或 Dispose 失败）会在同一 HWND/UID0
	// 留下旧注册；直接再 NIM_ADD 会一直失败。每次尝试前先尽力清掉残留。
	removeOrphanTrayIcon(u.mw.Handle())
	ni, err := walk.NewNotifyIcon(u.mw)
	if err != nil {
		// walk 在 NIM_ADD 成功后若 SETVERSION 或 NewMenu 失败不会自己删除，
		// 这里补一次 NIM_DELETE，避免残留注册挡住下一次重试。
		removeOrphanTrayIcon(u.mw.Handle())
		return fmt.Errorf("创建托盘图标: %w", err)
	}
	installed := false
	defer func() {
		if !installed {
			disposeTrayIcon(ni, u.mw.Handle())
		}
	}()

	// 初始就用对状态的图标，避免启动瞬间闪一下；之后由 refresh() 在切换时换。
	u.trayConnected = u.app.Status().Online
	if u.trayConnected {
		err = ni.SetIcon(u.iconGreen)
	} else {
		err = ni.SetIcon(u.iconGray)
	}
	if err != nil {
		return fmt.Errorf("设置托盘图标: %w", err)
	}

	u.ni = ni
	// 菜单每次右键弹出前全量重建（固定项 + config 文件动态区），
	// 文件增删改名立即反映到菜单里
	u.rebuildTrayMenu()

	// 双击托盘图标回到主窗口；右键弹出前重建菜单（刷新配置文件列表）
	ni.MouseDown().Attach(func(x, y int, button walk.MouseButton) {
		if button == walk.LeftButton {
			u.showWindow()
			return
		}
		if button == walk.RightButton {
			u.rebuildTrayMenu()
		}
	})

	if err := ni.SetVisible(true); err != nil {
		u.ni = nil
		return fmt.Errorf("显示托盘图标: %w", err)
	}
	installed = true
	return nil
}

// removeOrphanTrayIcon 尽力删除当前主窗口 UID0 可能残留的托盘注册。walk 的
// NewNotifyIcon 在 NIM_ADD 成功后若 NIM_SETVERSION 或 NewMenu 失败，会直接返回
// 错误而不发 NIM_DELETE；Dispose 在 NIM_DELETE 失败时也会留下注册。残留不清，
// 同一 hWnd/uID 的再次 NIM_ADD 会持续失败，自动补建永远起不来。
func removeOrphanTrayIcon(hwnd win.HWND) {
	nid := win.NOTIFYICONDATA{HWnd: hwnd, UID: 0}
	nid.CbSize = uint32(unsafe.Sizeof(nid) - unsafe.Sizeof(win.HICON(0)))
	win.Shell_NotifyIcon(win.NIM_DELETE, &nid)
}

// disposeTrayIcon 除了删除托盘注册，还要释放 walk 的 ContextMenu（HMENU 及里面
// 的 Action 都注册在全局表里）。NotifyIcon.Dispose 只做 NIM_DELETE；反复半失败
// 只调它会在 USER 句柄/全局 Action 表里持续泄漏。
func disposeTrayIcon(ni *walk.NotifyIcon, hwnd win.HWND) {
	if ni == nil {
		return
	}
	if err := ni.Dispose(); err != nil {
		removeOrphanTrayIcon(hwnd)
	}
	if menu := ni.ContextMenu(); menu != nil {
		menu.Dispose()
	}
}

// retryTrayLater 由 UI 线程调用，安排下一次托盘补建。explorer 没就绪时先让主窗口
// 可用，托盘能挂上再挂。
func (u *UI) retryTrayLater() {
	if u.quitting || u.ni != nil {
		return
	}
	time.AfterFunc(u.trayRetryWait, func() {
		select {
		case <-u.done:
			return
		default:
		}
		u.mw.Synchronize(u.retryTray)
	})
}

func (u *UI) retryTray() {
	if u.quitting || u.ni != nil {
		return
	}
	if err := u.buildTray(); err != nil {
		u.trayRetryWait = nextTrayRetryDelay(u.trayRetryWait)
		u.retryTrayLater()
		return
	}
	u.trayRetryWait = trayRetryInitial
	u.btnHide.SetEnabled(true)
	_ = u.mw.SetTitle("AntApp Link")
	// 恢复托盘前已经 Online 的会话不要补一次“连上 5 秒自动隐藏”：窗口正被
	// 用户看着，让下一次 refresh 把它当成刚上线会无故收走。先置 true，离线时
	// 同一次 refresh 会按实际状态改回 false。
	u.wasOnline = true
	u.app.Log().Info("托盘图标已恢复")
	u.refresh()
}

// nextTrayRetryDelay 给托盘补建加倍退避并封顶，免得 explorer 长时间不可用时
// 每秒都往它身上撞。
func nextTrayRetryDelay(current time.Duration) time.Duration {
	if current <= 0 {
		return trayRetryInitial
	}
	next := current * 2
	if next > trayRetryMax {
		return trayRetryMax
	}
	return next
}

// rebuildTrayMenu 全量重建托盘右键菜单：固定项 + config\*.antapp 动态配置区
// （OpenVPN 式——两个及以上文件才列出，正在用的显示「断开」，其余显示「连接」）。
func (u *UI) rebuildTrayMenu() {
	if u.ni == nil {
		return
	}
	menu := u.ni.ContextMenu()
	_ = menu.Actions().Clear()

	add := func(text string, onClick func()) {
		a := walk.NewAction()
		a.SetText(text)
		a.Triggered().Attach(onClick)
		menu.Actions().Add(a)
	}

	add("显示主窗口", u.showWindow)
	menu.Actions().Add(walk.NewSeparatorAction())
	add("连接 / 断开", u.onPrimary)

	files := ListInviteFiles(u.app.RootDir())
	if len(files) >= 2 {
		running := u.app.Status().Running
		current := u.app.CurrentSource()
		if !running {
			current = "" // 没连着就全部显示「连接」
		}
		menu.Actions().Add(walk.NewSeparatorAction())
		for _, name := range files {
			name := name
			if name == current {
				add("断开 "+name, func() {
					// 和主按钮一样要记下意图，否则守护 30 秒后看到「不在线但期望连接」
					// 又把它连回来 —— 用户明确点了断开，隧道自己回来是不能接受的。
					u.wantConnected.Store(false)
					go func() {
						_ = u.app.Disconnect()
						u.mw.Synchronize(u.refresh)
					}()
				})
			} else {
				add("连接 "+name, func() {
					if u.adoptBusy {
						return
					}
					u.adoptBusy = true
					go func() {
						if u.adoptByName(name) {
							u.app.Log().Info(fmt.Sprintf("已切换到配置 %s", name))
						}
						u.adoptBusy = false
						u.mw.Synchronize(u.refresh)
					}()
				})
			}
		}
	}

	menu.Actions().Add(walk.NewSeparatorAction())
	add("导入连接码", u.onImport)
	add("打开配置目录", u.onOpenConfigDir)
	add("查看日志文件", u.onOpenLog)
	add("检查更新", u.onCheckUpdate)
	menu.Actions().Add(walk.NewSeparatorAction())

	autostart := walk.NewAction()
	autostart.SetText("开机自启")
	autostart.SetChecked(AutostartEnabled())
	autostart.Triggered().Attach(func() {
		// 勾选状态只在真的成功之后才改：schtasks 可能被组策略拒绝，先打勾再失败
		// 会让用户以为重启后会自动启动，实际不会。Checked() 要在主线程读。
		wasChecked := autostart.Checked()
		go func() {
			if wasChecked {
				if err := DisableAutostart(); err != nil {
					ShowMessage("AntApp Link", "关闭开机自启失败："+err.Error())
					return
				}
				u.mw.Synchronize(func() { autostart.SetChecked(false) })
				return
			}
			if err := EnableAutostart(); err != nil {
				ShowMessage("AntApp Link", "设置开机自启失败："+err.Error())
				return
			}
			u.mw.Synchronize(func() { autostart.SetChecked(true) })
		}()
	})
	menu.Actions().Add(autostart)
	menu.Actions().Add(walk.NewSeparatorAction())
	add("退出", u.quit)
}

func (u *UI) showWindow() {
	// 用户主动打开窗口就取消「连上 5 秒后自动收起」的计时。不取消的话，连上后
	// 立刻点开窗口，它会显示两三秒又自己消失，看着像程序把自己关了。
	u.hideAt = time.Time{}
	u.mw.Show()
	u.mw.Activate()
}

func (u *UI) refreshLoop() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-u.done:
			return
		case <-ticker.C:
			// walk 要求所有控件操作回到主线程
			u.mw.Synchronize(u.refresh)
		}
	}
}

// adoptCandidate 按文件名采用配置并重连。用户的文件保持原名原内容不动 ——
// 客户端只在连接时读它，不复制不改名。返回是否成功。
func (u *UI) adoptByName(name string) bool {
	inv, err := LoadInviteFile(u.app.RootDir(), name)
	if err != nil {
		u.alert("读取连接码文件失败", err.Error())
		return false
	}
	if err := u.app.UpdateInvite(inv, name); err != nil {
		u.alert("切换配置失败", err.Error())
		return false
	}
	// 采纳某个配置就意味着「用户期望连上」：不置这一位的话，先点过「断开连接」
	// （wantConnected=false）再从托盘切换配置，就永远不会自动重连。
	u.wantConnected.Store(true)
	// watchInvite 是后台协程调进来的，控件操作必须回主线程
	u.mw.Synchronize(u.refresh)
	go func() {
		_ = u.app.Connect()
		u.mw.Synchronize(u.refresh)
	}()
	return true
}

// pickConfig 弹出配置选择列表：只显示文件名。列表顺序固定按文件名排序，
// 当前使用的行内标注「（当前使用）」——顺序不能随当前配置变（当前项挪首位会让用户按记忆点错行）。
// currentSource 非空时列表首位放当前正在用的文件并标注；返回选中的文件名。
func (u *UI) pickConfig(currentSource string, names []string) (string, bool) {
	// 列表顺序固定按文件名排序，当前使用的行内标注「（当前使用）」。
	items := make([]string, len(names))
	for i, n := range names {
		items[i] = n
		if n == currentSource {
			items[i] += "　（当前使用）"
		}
	}

	var dlg *walk.Dialog
	var lb *walk.ListBox
	var btnOK *walk.PushButton
	chosen := false
	pick := func() {
		if lb.CurrentIndex() >= 0 {
			chosen = true
			dlg.Accept()
		}
	}
	if err := (Dialog{
		AssignTo: &dlg,
		Title:    "选择要使用的配置",
		MinSize:  Size{Width: 460, Height: 300},
		Layout:   VBox{Margins: Margins{Left: 16, Top: 16, Right: 16, Bottom: 16}, Spacing: 10},
		Children: []Widget{
			Label{Text: "config 文件夹里有多个连接码，单击选中一行，再点下面的按钮；双击行直接使用："},
			ListBox{
				AssignTo: &lb,
				Model:    items,
				OnCurrentIndexChanged: func() {
					btnOK.SetEnabled(lb.CurrentIndex() >= 0)
				},
				OnItemActivated: pick, // 双击行直接采用
			},
			Composite{
				Layout: HBox{MarginsZero: true, Spacing: 8},
				Children: []Widget{
					HSpacer{},
					PushButton{
						AssignTo:  &btnOK,
						Text:      "使用选中的",
						MinSize:   Size{Width: 110},
						Enabled:   false, // 没选中行之前禁用，防止误提交默认行
						OnClicked: pick,
					},
					PushButton{Text: "取消", MinSize: Size{Width: 80}, OnClicked: func() { dlg.Cancel() }},
				},
			},
		},
	}).Create(u.mw); err != nil {
		u.alert("无法显示选择窗口", err.Error())
		return "", false
	}
	dlg.Run()
	if !chosen {
		return "", false
	}
	idx := lb.CurrentIndex()
	if idx < 0 || idx >= len(names) {
		return "", false
	}
	u.app.Log().Info(fmt.Sprintf("配置选择结果：列表共 %d 项，用户选定第 %d 项 = %s", len(names), idx+1, names[idx]))
	return names[idx], true
}

func (u *UI) refresh() {
	if u.quitting {
		return // quit 已经把状态改成“正在退出”，别被每秒刷新覆盖/重新启用按钮
	}
	st := u.app.Status()
	configured := u.app.Configured()

	// 操作进行中的渲染优先：按钮和状态行立刻给出过渡态，
	// 绝不能让用户对着一个没变化的界面猜程序死活。
	busyOp := u.busyOp
	switch {
	case busyOp == "" && st.Connecting:
		busyOp = "connect"
	case busyOp == "" && st.Disconnecting:
		busyOp = "disconnect"
	}

	var state string
	switch {
	case !configured:
		state = "当前状态: 未配置连接码"
	case busyOp == "disconnect":
		state = "当前状态: 正在断开…"
	case busyOp == "porttest":
		state = "当前状态: 正在测试节点端口…"
	case busyOp == "connect" || busyOp == "reconnect":
		state = "当前状态: 正在连接…"
	case st.PendingRestore:
		// 上次断开没还原干净：自动守护在重试还原，Connect 此时会被拒绝。
		// 不单独说明的话用户只会看到「未连接」，不知道系统里还留着隧道路由/DNS。
		state = "当前状态: 网络配置待恢复（重试还原中）"
	case !st.Running:
		state = "当前状态: 未连接"
	case st.Online:
		state = "当前状态: 已连接"
	case st.DataPathBroken:
		// 控制连接还在、UDP 数据面不通。这里必须说清楚是「数据通道」的问题，
		// 否则用户只会看到「已连接却打不开网页」—— 那就是当初把控制改成 UDP 的初衷。
		state = "当前状态: 数据通道异常（UDP 不通）"
	default:
		state = "当前状态: 连接中…"
	}
	if configured && st.Online && busyOp == "" {
		state += fmt.Sprintf("（延迟 %d ms）", st.RTT.Milliseconds())
	}
	if u.pending != nil {
		state += fmt.Sprintf("　·　有新版本 %s", u.pending.Version)
	}
	u.lblState.SetText(state)
	if src := u.app.CurrentSource(); src != "" {
		u.lblCfg.SetText("配置文件: " + src)
	} else {
		u.lblCfg.SetText("")
	}

	// 上次的错误比「服务端 x」更有用，就写进日志区（每条错误只记一次，不刷屏），
	// 状态行保持干净的「服务端 x」。
	if configured && !st.Online && st.LastError != "" && st.LastError != u.lastLoggedErr {
		u.lastLoggedErr = st.LastError
		u.app.Log().Warn("连接失败", "err", st.LastError)
	}
	switch {
	case busyOp != "":
		u.lblIP.SetText("正在交换网络配置，请稍候…")
	case st.Online:
		u.lblIP.SetText(fmt.Sprintf("分配 IP: %s", st.TunnelIP))
	case configured:
		u.lblIP.SetText("服务端: " + st.Server)
	default:
		u.lblIP.SetText("分配 IP: —")
	}

	// 流量按本次连接累计；断开重连会新开一个隧道实例，计数从零开始
	if st.Running {
		u.lblTraffic.SetText(fmt.Sprintf("接收 %s / 发送 %s",
			formatBytes(st.RxBytes), formatBytes(st.TxBytes)))
	} else {
		u.lblTraffic.SetText("接收 — / 发送 —")
	}

	// 后台自动重连也要显示成「连接中…」，否则日志在刷、按钮却停在「连接」，用户会
	// 以为程序卡死了。但只在「还没连上」时算：隧道已连上（Running=true）而暂时
	// !Online（自检的三秒窗口、或会话级重连中）时要留出「断开连接」这个出口。
	autoRetry := busyOp == "" && !st.Online && !st.Running && u.wantConnected.Load()
	switch {
	case busyOp == "disconnect":
		u.btnPrimary.SetText("断开中…")
		u.btnPrimary.SetEnabled(false)
	case busyOp == "porttest":
		u.btnPrimary.SetText("断开连接")
		u.btnPrimary.SetEnabled(false)
	case !configured:
		// 放在 autoRetry 之前：坏连接码会让 configured=false 而 wantConnected=true
		// （启动时置的），那种情况要显示「导入连接码」让人能重新导入
		u.btnPrimary.SetText("导入连接码")
		u.btnPrimary.SetEnabled(true)
	case busyOp == "reconnect":
		// 断开+连接的组合操作，中途取消的语义不清（算连上还是算断开？），
		// 所以这一路仍然只显示进行中。
		u.btnPrimary.SetText("连接中…")
		u.btnPrimary.SetEnabled(false)
	case busyOp == "connect" || st.Connecting:
		// 只有还处在可取消阶段才给「取消连接」。过了 Apply 那个点再显示可取消、点下去
		// 却没反应，比直接写「连接中…」更让人困惑。
		if u.app.CanCancelConnect() {
			u.btnPrimary.SetText("取消连接")
			u.btnPrimary.SetEnabled(true)
		} else {
			u.btnPrimary.SetText("连接中…")
			u.btnPrimary.SetEnabled(false)
		}
	case autoRetry:
		u.btnPrimary.SetText("连接中…")
		u.btnPrimary.SetEnabled(false)
	case st.Running:
		u.btnPrimary.SetText("断开连接")
		u.btnPrimary.SetEnabled(true)
	default:
		u.btnPrimary.SetText("连接")
		u.btnPrimary.SetEnabled(true)
	}
	u.btnReconn.SetEnabled(configured && st.Running && busyOp == "")
	if busyOp == "porttest" {
		u.btnPortTest.SetText("测试中…")
		u.btnPortTest.SetEnabled(false)
	} else {
		u.btnPortTest.SetText("Node端口测试")
		u.btnPortTest.SetEnabled(configured && st.Running)
	}

	if u.ni != nil {
		// 托盘颜色 = 隧道通没通：已连接鲜绿，其余（未连/连接中/未配置）黑灰。
		// 只在状态切换时 SetIcon，每秒重设会让图标闪烁。
		if color := busyOp == "" && st.Online; color != u.trayConnected {
			u.trayConnected = color
			icon := u.iconGray
			if color {
				icon = u.iconGreen
			}
			_ = u.ni.SetIcon(icon)
		}
		switch {
		case busyOp == "disconnect":
			u.ni.SetToolTip("AntApp Link · 正在断开…")
		case busyOp != "" || st.Connecting || (st.Running && !st.Online):
			u.ni.SetToolTip("AntApp Link · 连接中…")
		case !configured:
			u.ni.SetToolTip("AntApp Link · 未配置连接码")
		case !st.Running:
			if u.wantConnected.Load() {
				u.ni.SetToolTip("AntApp Link · 自动重连中…")
			} else {
				u.ni.SetToolTip("AntApp Link · 未连接")
			}
		case st.Online:
			u.ni.SetToolTip(fmt.Sprintf("AntApp Link · 已连接 %s · %d ms", st.TunnelIP, st.RTT.Milliseconds()))
		default:
			u.ni.SetToolTip("AntApp Link · 连接中…")
		}
	}

	// 日志会话切换（启动/重连/切配置）时清空界面日志，避免新旧混在一起。
	if epoch := LogResetEpoch(); epoch != u.lastLogReset {
		u.lastLogReset = epoch
		if n := u.txtLog.TextLength(); n > 0 {
			u.txtLog.SetTextSelection(0, n)
			u.txtLog.ReplaceSelectedText("", false)
		}
		u.logSeq = 0
	}

	// 日志只做增量追加，绝不整体 SetText。
	//
	// SetText 走的是 WM_SETTEXT，之后这个只读框的选择会变成「全选」，一有焦点就
	// 整片画成蓝底。之后无论用 EM_SETSEL 去清、还是只用滚动消息绕开，都压不住 ——
	// 三种写法都试过，见 git 历史（dc4e6dc / 2fdfafc / f27a79a）。
	//
	// 改成只追加新行：控件从空开始，选择状态就永远停在初始值，不给它变全选的机会。
	if newLines, seq := u.logs.Since(u.logSeq); len(newLines) > 0 {
		u.logSeq = seq
		max := u.logMaxUnits()
		fitted := make([]string, len(newLines))
		for i, l := range newLines {
			fitted[i] = fitLogLineTo(l, max)
		}
		u.txtLog.AppendText(strings.Join(fitted, "\r\n") + "\r\n")
		u.trimLog()

		const (
			wmVScroll = 0x0115
			sbBottom  = 7
		)
		u.txtLog.SendMessage(wmVScroll, sbBottom, 0)
	}

	// 连上 5 秒后再收进托盘，留出时间让人看清状态；期间又断线就取消，重连重新
	// 计时。hintTray 自带「只提示一次」，所以气泡只在头一回弹。
	if u.ni != nil && st.Online && !u.wasOnline {
		u.hideAt = time.Now().Add(5 * time.Second)
	}
	if !st.Online {
		u.hideAt = time.Time{}
	}
	if u.ni != nil && !u.hideAt.IsZero() && !time.Now().Before(u.hideAt) {
		u.hideAt = time.Time{}
		u.mw.Hide()
		u.hintTray()
	}
	u.wasOnline = st.Online
}

// trimLog 把界面日志控制在可控长度内：只留最近约 56K 字符（约 400 行）。
// 多行 EDIT 默认 65535 字上限，超过后 AppendText 会静默失效；完整历史在日志文件。
func (u *UI) trimLog() {
	n := u.txtLog.TextLength()
	if n <= logTrimThreshold {
		return
	}
	u.txtLog.SetTextSelection(0, n-logTrimKeep)
	u.txtLog.ReplaceSelectedText("", false)
}

// logMaxUnits 按日志区当前宽度算能放多少显示单位（ASCII=1，中文=2）。
//
// 时间列在行首、截断从行尾做，所以时间永远保留；窗口拉宽后重排（relayoutLog）
// 也用它。
func (u *UI) logMaxUnits() int {
	w := u.txtLog.BoundsPixels().Width
	if w <= 0 {
		w = 500
	}
	// 按 7px/单位估算是偏乐观的（实际字体或高 DPI 下更宽），留 3 个单位余量，
	// 否则截断后的行仍会超宽，控件把结尾的 … 折到下一行。
	units := (w-17)/7 - 3 // 滚动条约 17px
	if units < 20 {
		units = 20
	}
	return units
}

// relayoutLog 按当前窗口宽度重排已显示的日志：窗口拉宽/收窄时旧行也跟着变。
func (u *UI) relayoutLog() {
	if u.mw == nil || u.txtLog == nil {
		return
	}
	max := u.logMaxUnits()
	var b strings.Builder
	for _, l := range u.logs.Tail(0) {
		b.WriteString(fitLogLineTo(l, max))
		b.WriteString("\r\n")
	}
	// resize 时整框重绘可以接受：选择/滚动位置会重置，但窗口大小变化本来就是用户主动操作。
	u.txtLog.SetText(b.String())
	u.logSeq = u.logs.Seq()
	const (
		wmVScroll = 0x0115
		sbBottom  = 7
	)
	u.txtLog.SendMessage(wmVScroll, sbBottom, 0)
}

// Connect/Disconnect 会做网络操作（探测、改路由、跑 PowerShell），不能卡住界面线程。
// busyOp 让按钮在点击的一瞬间就给出过渡态并禁用 —— 旧版这里十几秒没有任何变化，
// 用户以为没点上，反复点击还会跟进行中的网络还原撞车。
func (u *UI) onPrimary() {
	// 手动连接中、或自动重连正在跑一次尝试：再点都是「取消」。
	// 意图标志必须一起放下：keepConnected 每轮都看它，留着的话过 30 秒又自己连回来，
	// 用户看到的是「明明取消了却还是连上了」。
	if u.busyOp == "connect" || (u.busyOp == "" && u.app.Status().Connecting) {
		u.wantConnected.Store(false)
		u.app.CancelConnect()
		return
	}
	if u.busyOp != "" {
		return
	}
	if !u.app.Configured() {
		if files := ListInviteFiles(u.app.RootDir()); len(files) == 1 {
			if u.adoptByName(files[0]) {
				u.app.Log().Info(fmt.Sprintf("已选用配置 %s", files[0]))
			}
			return
		}
		u.onImport()
		return
	}
	op := "connect"
	if u.app.Status().Running {
		op = "disconnect"
	}
	// 记下用户意图：断开之后不能让自动重连守护把隧道又连回来
	u.wantConnected.Store(op != "disconnect")
	u.busyOp = op
	u.refresh() // 立刻渲染过渡态，不等下一秒的定时刷新
	go func() {
		if op == "disconnect" {
			_ = u.app.Disconnect()
		} else {
			_ = u.app.Connect()
		}
		u.mw.Synchronize(func() {
			u.busyOp = ""
			u.refresh()
		})
	}()
}

func (u *UI) onReconnect() {
	if u.busyOp != "" {
		return
	}
	u.wantConnected.Store(true)
	u.busyOp = "reconnect"
	u.refresh()
	go func() {
		_ = u.app.Disconnect()
		_ = u.app.Connect()
		u.mw.Synchronize(func() {
			u.busyOp = ""
			u.refresh()
		})
	}()
}

// keepConnected 是常驻的自动重连守护：只要用户还期望连接、而隧道没在线，就按退避重试。
//
// 判据必须是 Status().Online，而不是 Connect() 的返回值：后者返回 nil 只代表隧道建立，
// 而出网自检是在它之后才跑的，失败会立刻自动断开并还原网络（日志里「已连接」8 秒后
// 紧跟「出网自检失败，自动断开」就是这种）。早先的写法只重试到第一次 Connect 成功
// 为止，那之后就再也没人重连 —— 表现就是「触发过重连，却没有任何动作、一直不连接」。
//
// 用户点「断开连接」会把 wantConnected 置 false，这里随即收手。
func (u *UI) keepConnected() {
	delay := 30 * time.Second
	// 上一轮尝试之后有没有真正稳定在线过。Connect() 返回 nil 只代表隧道建立，出网自检
	// 是 3 秒后的异步 goroutine、失败会立刻自己 Disconnect —— 只看返回值判断成败，
	// 这条循环就永远不会退避，服务端出口真出不去时变成每 30 秒「接管用户网络 → 3 秒
	// → 自检失败 → 还原」无限刷。
	lastFailed := false
	for {
		// 等待期间报倒计时：只打一行"将在 N 秒后重连"的话，用户盯着界面看不出程序
		// 是在等还是在睡觉，容易误以为卡死了。
		if !u.waitBeforeReconnect(delay) {
			return
		}
		st := u.app.Status()
		switch reconnectStepFor(st, u.wantConnected.Load()) {
		case stepReset:
			// 用户不想连 / 正在更新 / 已经在线：退避清零，继续盯着。
			delay = 30 * time.Second
			lastFailed = false
		case stepWait:
			// 上一次连接或断开还没结束，等它收尾，本轮不动退避。
		case stepRecover:
			// 上次断开没把网络还原干净：Connect 会被拒绝，只能重试 Disconnect。
			if lastFailed {
				delay = nextReconnectDelay(delay)
			}
			u.app.Log().Warn(fmt.Sprintf("网络配置待恢复，%d 秒后重试还原", int(delay.Seconds())))
			if err := u.app.Disconnect(); err != nil {
				u.app.Log().Warn("重试还原网络失败", "err", err)
			}
			lastFailed = true
		case stepConnect:
			if lastFailed {
				delay = nextReconnectDelay(delay)
			}
			u.app.Log().Info(fmt.Sprintf("隧道不在线，%d 秒后自动重连 %s",
				int(delay.Seconds()), u.app.CurrentSource()))
			_ = u.app.Connect()
			lastFailed = true // 下一轮若已 Online 会清零，否则继续退避
		}
	}
}

// nextReconnectDelay 把退避翻倍并钳在 5 分钟。非正值（零值或异常调用）退回 30 秒，
// 避免一直传 0 永远不等待。
func nextReconnectDelay(current time.Duration) time.Duration {
	if current <= 0 {
		return 30 * time.Second
	}
	next := current * 2
	if next > 5*time.Minute {
		return 5 * time.Minute
	}
	return next
}

// reconnectStep 是自动守护在某一轮该做什么。
type reconnectStep int

const (
	// stepReset：没有动作，退避清零后继续盯（用户不想连、正在更新、已在线）。
	stepReset reconnectStep = iota
	// stepWait：上一次连接/断开还没结束，等下一轮。
	stepWait
	// stepConnect：不在线且可以连。
	stepConnect
	// stepRecover：还有一笔网络还原没做完，先重试还原再谈连接。
	stepRecover
)

// reconnectStepFor 决定自动守护这一轮做什么。
//
// 抽成纯函数是为了能测「待还原时先恢复、而不是反复撞 Connect 的拒绝」这条规则 ——
// 它在真实界面里没法自动化触发，靠人眼审查容易漏。
func reconnectStepFor(st AppStatus, wantConnected bool) reconnectStep {
	switch {
	case st.Updating:
		// 更新交接期间绝不动网络：旧版已经让出单实例锁，新版马上要接管。
		// ApplyUpdate 在 Disconnect 失败时会立刻复位 updating，下一轮就会走
		// stepRecover，不会把待还原现场一直晾着。
		return stepReset
	case st.PendingRestore:
		// 待还原优先于「用户不想连」：用户点的是「断开隧道」，不是「把半接管的
		// 路由/DNS 留在系统里」。恢复只调 Disconnect，不会反手把隧道连上。
		return stepRecover
	case !wantConnected:
		return stepReset
	case st.Online:
		return stepReset
	case st.Connecting || st.Disconnecting:
		return stepWait
	default:
		return stepConnect
	}
}

// waitBeforeReconnect 等待 delay，期间每 20 秒报一次剩余时间。
//
// 等待期间隧道如果自己恢复了就提前收工：否则会出现「明明连着，日志还在报还剩 N 秒」
// 这种自相矛盾的输出（守护循环是先等再查状态，刚连上时那一轮也在等）。
// 返回 false 表示 UI 正在退出，调用方应当直接收手。
func (u *UI) waitBeforeReconnect(delay time.Duration) bool {
	const step = 20 * time.Second
	left := delay
	for left > 0 {
		wait := step
		if left < wait {
			wait = left
		}
		select {
		case <-u.done:
			return false
		case <-time.After(wait):
		}
		left -= wait
		// 用户点了「断开连接」：立刻收手，别再报倒计时。
		// 他刚点完断开却看到「等待重连：还剩 N 秒」，会以为程序在偷偷重连。
		if !u.wantConnected.Load() {
			return true
		}
		if u.app.Status().Online {
			return true
		}
		if left > 0 {
			u.app.Log().Info(fmt.Sprintf("等待重连：还剩 %d 秒", int(left.Seconds())))
		}
	}
	return true
}

func (u *UI) onHide() {
	if u.ni == nil {
		return
	}
	u.mw.Hide()
	u.hintTray()
}

// onPortTest 借 Pi 官方 checker 容器把 10 个转发端口完整测一遍。
// 隧道必须在线（测试要穿过云服转发），期间所有操作按钮锁死防重入。
func (u *UI) onPortTest() {
	if u.busyOp != "" {
		return
	}
	st := u.app.Status()
	if !st.Running {
		u.app.Log().Warn("隧道未连接，先连接后再测试端口")
		return
	}
	host, _, err := net.SplitHostPort(st.Server)
	if err != nil {
		host = st.Server
	}
	u.busyOp = "porttest"
	u.refresh()
	go func() {
		log := u.app.Log()
		results, err := RunPortTest(host, log)
		u.mw.Synchronize(func() {
			if err != nil {
				log.Warn(fmt.Sprintf("节点端口测试未完成: %v", err))
			} else {
				ok := 0
				for _, r := range results {
					if r.OK {
						ok++
					}
				}
				log.Info(fmt.Sprintf("节点端口测试完成：%d 个端口中 %d 个通，节点已恢复运行", len(results), ok))
			}
			u.busyOp = ""
			u.refresh()
		})
	}()
}

// hintTray 第一次收进托盘时说一声，之后不再打扰。
//
// 「隐藏」按钮走的是这里，而点 X 走 Closing 事件 —— 两条路都要提示，否则
// 用户从按钮收起窗口时就完全没反馈（实测就是这么漏掉的）。
//
// 气泡停多久由系统的「通知显示时长」决定（默认 5 秒），程序改不了：Vista 之后
// uTimeout 被忽略，试过自己再发一条空 NIF_INFO 去收掉，结果系统把图标状态也
// 一起改坏、之后干脆不显示了，所以不再干预。
func (u *UI) hintTray() {
	if u.ni == nil || u.trayHinted {
		return
	}
	u.trayHinted = true
	_ = u.ni.ShowInfo("AntApp Link 仍在运行",
		"窗口已收进托盘，专线保持连接。\n双击托盘图标可以重新打开，右键菜单里可以退出。")
}

// ---------- 在线更新 ----------

// autoCheckUpdate 在界面出来之后静默查一次，不打扰用户。
func (u *UI) autoCheckUpdate() {
	// 先等隧道连上、再稳 30 秒才查：没连上时海外流量没有隧道路由，访问 GitHub
	// 必定超时，白跑一次还会在日志里留一条「更新源不可用」；刚连上那几秒
	// 路由与 DNS 接管也未必落定，所以额外再等一段。
	// 等不到就先跳过这一轮，交给下面每小时的循环重试。
	if u.waitTunnelReady(5 * time.Minute) {
		u.checkUpdate(false)
	}

	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-u.done:
			return
		case <-ticker.C:
			if u.app.Status().Online {
				u.checkUpdate(false)
			}
		}
	}
}

// waitTunnelReady 等隧道就绪后再稳 30 秒；超时或界面已关闭返回 false。
func (u *UI) waitTunnelReady(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for !u.app.Status().Online {
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-u.done:
			return false
		case <-time.After(time.Second):
		}
	}
	select {
	case <-u.done:
		return false
	case <-time.After(30 * time.Second):
	}
	return true
}

func (u *UI) onCheckUpdate() { go u.checkUpdate(true) }

func (u *UI) checkUpdate(manual bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	m, err := u.app.CheckUpdate(ctx, !manual)

	u.mw.Synchronize(func() {
		switch {
		case m != nil:
			u.pending = m
			u.btnUpdate.SetText("更新到 " + m.Version)
			u.btnUpdate.SetVisible(true)
			u.refresh()
			if manual {
				u.askUpdate()
			} else {
				// 自动更新：检测到新版本直接静默下载并应用，无需手动点击。
				// 失败只记日志，按钮保留供手动重试。
				go u.autoApplyUpdate(m)
			}
		case err != nil:
			if manual {
				hint := ""
				if !u.app.Status().Running {
					hint = "\n\n当前未连接隧道——更新服务器在国外，直连可能不稳定，连接后再试通常就能成功。"
				}
				walk.MsgBox(u.mw, "检查更新失败", err.Error()+hint, walk.MsgBoxIconWarning)
			}
		default:
			if manual {
				walk.MsgBox(u.mw, "已是最新",
					fmt.Sprintf("当前版本 %s 已经是最新的。", Version), walk.MsgBoxIconInformation)
			}
		}
	})
}

func (u *UI) onUpdate() { u.askUpdate() }

func (u *UI) askUpdate() {
	m := u.pending
	if m == nil {
		return
	}
	notes := strings.TrimSpace(m.Notes)
	if notes != "" {
		notes = "\n\n更新说明：\n" + truncateRunes(notes, 300)
	}
	if walk.MsgBox(u.mw, "更新到 "+m.Version,
		fmt.Sprintf("当前版本：%s\n新版本：%s%s\n\n"+
			"下载并更新吗？更新会先断开连接、还原网络，随后自动重启。",
			Version, m.Version, notes),
		walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) != walk.DlgCmdYes {
		return
	}

	u.btnUpdate.SetEnabled(false)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
		defer cancel()

		newExe, err := u.app.DownloadUpdate(ctx, m)
		if err != nil {
			u.mw.Synchronize(func() {
				u.btnUpdate.SetEnabled(true)
				walk.MsgBox(u.mw, "下载更新包失败", err.Error(), walk.MsgBoxIconWarning)
			})
			return
		}

		u.mw.Synchronize(func() {
			if walk.MsgBox(u.mw, "下载完成",
				"更新包已通过校验。\n\n点「是」马上重启到新版本；点「否」下次启动时再更新。",
				walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) != walk.DlgCmdYes {
				u.btnUpdate.SetEnabled(true)
				return
			}
			u.applyUpdate(newExe)
		})
	}()
}

// autoApplyUpdate 静默自动更新：下载 → 校验 → 应用重启，全程无交互。
// 失败只记日志，界面按钮保留供手动重试。
func (u *UI) autoApplyUpdate(m *update.Manifest) {
	u.app.Log().Info(fmt.Sprintf("检测到新版本 %s，开始自动更新", m.Version))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	newExe, err := u.app.DownloadUpdate(ctx, m)
	if err != nil {
		u.app.Log().Warn(fmt.Sprintf("自动更新下载失败: %v（可手动点「更新到 %s」重试）", err, m.Version))
		return
	}
	u.app.Log().Info("更新包校验通过，正在应用并重启……")

	done := make(chan struct{})
	u.mw.Synchronize(func() {
		defer close(done)
		if err := u.app.ApplyUpdate(newExe); err != nil {
			u.app.Log().Warn(fmt.Sprintf("自动更新应用失败: %v（可手动点「更新到 %s」重试）", err, m.Version))
			u.btnUpdate.SetEnabled(true)
			return
		}
		u.quitting = true
		os.Exit(0)
	})
	<-done
}

// applyUpdate 已经回到主线程：替换文件、拉起新版，然后立刻退出自己 ——
// 此刻磁盘上的文件名已经归新版所有了。
func (u *UI) applyUpdate(newExe string) {
	if err := u.app.ApplyUpdate(newExe); err != nil {
		walk.MsgBox(u.mw, "更新失败", err.Error(), walk.MsgBoxIconWarning)
		u.btnUpdate.SetEnabled(true)
		return
	}
	u.quitting = true
	os.Exit(0)
}

// 卸载入口刻意不放在这个托盘菜单里：它紧挨着「退出」，而卸载是不可逆的，
// 误点代价太大。改由安装目录里的「卸载 AntApp Link」快捷方式承担。

// config 里一个文件直接连，多个弹列表让用户挑，零个引导导入。
func (u *UI) resolveFromConfigDir() {
	files := ListInviteFiles(u.app.RootDir())
	if len(files) == 0 {
		u.onImport()
		return
	}
	var name string
	if len(files) == 1 {
		name = files[0]
	} else {
		if dups := DuplicateFileNames(files); len(dups) > 0 {
			walk.MsgBox(u.mw, "检测到同名配置",
				fmt.Sprintf("config 文件夹里有多个同名的文件：%s。\n\n名字一样分不清谁是谁，请在下面的列表里选择要使用的；多余的建议删掉。",
					strings.Join(dups[0].Files, "、")),
				walk.MsgBoxIconWarning)
		}
		picked, ok := u.pickConfig("", files)
		if !ok {
			return
		}
		// 提交前把将要使用的文件名亮出来让用户确认——选择列表里的高亮行
		// 不一定就是用户心里想的那行，这一步兜底
		name = picked
		if walk.MsgBox(u.mw, "确认使用这个配置",
			fmt.Sprintf("将使用配置文件：%s\n\n确认并连接？", name),
			walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) != walk.DlgCmdYes {
			return
		}
	}
	if u.adoptByName(name) {
		u.app.Log().Info(fmt.Sprintf("已选用配置 %s", name))
	}
}

// onImport 导入连接码：先问来源，再走对应的读取方式。
//
// 两条路都得有 —— 服务端 invite 出来的是文件，用户拷到节点机上得能选；
// 而单行 antapp:// 码通常是从聊天窗口复制的，读剪贴板最省事。
func (u *UI) onImport() {
	fromFile, ok := u.askImportSource()
	if !ok {
		return
	}

	var raw string
	if fromFile {
		dlg := new(walk.FileDialog)
		dlg.Title = "选择连接码文件"
		dlg.Filter = "AntApp Link 连接码 (*.antapp)|*.antapp"
		chosen, err := dlg.ShowOpen(u.mw)
		if err != nil {
			u.alert("打开文件对话框失败", err.Error())
			return
		}
		if !chosen {
			return
		}
		raw = dlg.FilePath
	} else {
		text, err := ReadClipboard()
		if err != nil {
			u.alert("读取剪贴板失败", err.Error())
			return
		}
		raw = text
	}

	inv, err := LoadInvite(raw)
	if err != nil {
		where := "剪贴板里没有可用的连接码"
		if fromFile {
			where = "这个文件里没有可用的连接码"
		}
		u.alert(where, "需要服务端生成的 .antapp 连接码文件，或整行 antapp:// 连接码。\n\n"+err.Error())
		return
	}

	// 导入只负责把连接码放好并切过去，界面上会提示「现在可以点连接」——
	// 所以这里明确清掉自动重连意图：否则 keepConnected 会抢在用户点击之前自己连上，
	// 和那句提示自相矛盾。
	u.wantConnected.Store(false)

	// 导入 = 把连接码文件原样复制进 config\（保留你的名字），再切换连接。别卡住界面线程
	go func() {
		var source string
		if fromFile {
			if _, err := ImportInviteFile(u.app.RootDir(), raw); err != nil {
				u.alert("保存连接码失败", err.Error())
				return
			}
			source = filepath.Base(raw)
		} else {
			name, err := ImportInviteBytes(u.app.RootDir(), "导入的连接码.antapp", []byte(strings.TrimSpace(raw)))
			if err != nil {
				u.alert("保存连接码失败", err.Error())
				return
			}
			source = name
		}
		if err := u.app.UpdateInvite(inv, source); err != nil {
			u.alert("切换连接码失败", err.Error())
			return
		}
		u.mw.Synchronize(func() {
			u.refresh()
			walk.MsgBox(u.mw, "连接码已导入",
				fmt.Sprintf("服务端：%s\n节点名：%s\n\n现在可以点「连接」了。", inv.Server, inv.Name),
				walk.MsgBoxIconInformation)
		})
	}()
}

// askImportSource 问连接码从哪来。ok=false 表示用户取消。
func (u *UI) askImportSource() (fromFile bool, ok bool) {
	var dlg *walk.Dialog

	if err := (Dialog{
		AssignTo: &dlg,
		Title:    "导入连接码",
		Icon:     u.icon,
		Size:     Size{Width: 470, Height: 210},
		MinSize:  Size{Width: 430, Height: 190},
		Layout:   VBox{Margins: Margins{Left: 16, Top: 16, Right: 16, Bottom: 16}, Spacing: 10},
		Children: []Widget{
			Label{Text: "连接码从哪里来？", Font: Font{PointSize: 10}},
			Label{Text: "服务端生成的 .antapp 连接码文件，\n或者聊天窗口里复制好的整行 antapp:// 连接码。"},
			Composite{
				Layout: HBox{MarginsZero: true, Spacing: 8},
				Children: []Widget{
					PushButton{
						Text: "从文件导入…", MinSize: Size{Width: 120}, MaxSize: Size{Width: 120},
						OnClicked: func() { fromFile, ok = true, true; dlg.Accept() },
					},
					PushButton{
						Text: "从剪贴板导入", MinSize: Size{Width: 120}, MaxSize: Size{Width: 120},
						OnClicked: func() { fromFile, ok = false, true; dlg.Accept() },
					},
					HSpacer{},
					PushButton{
						Text: "取消", MinSize: Size{Width: 80}, MaxSize: Size{Width: 80},
						OnClicked: func() { dlg.Cancel() },
					},
				},
			},
		},
	}).Create(u.mw); err != nil {
		u.alert("打开导入窗口失败", err.Error())
		return false, false
	}

	dlg.Run()
	return fromFile, ok
}

// onOpenConfigDir 打开 config\ —— 用户从这里拿连接码、换连接码。
//
// 打开的是配置目录而不是程序目录：程序目录里就是一堆 exe/dll，没什么可看的；
// 用户点这个菜单，想找的基本都是那个 node.antapp。
func (u *UI) onOpenConfigDir() {
	go func() {
		dir := ConfigDir(u.app.RootDir())
		if err := os.MkdirAll(dir, 0o700); err != nil {
			u.alert("打开配置目录失败", err.Error())
			return
		}
		if err := openInExplorer(dir); err != nil {
			u.alert("打开配置目录失败", err.Error())
		}
	}()
}

// onOpenLog 用系统默认程序打开当前会话的日志文件。
func (u *UI) onOpenLog() {
	path := CurrentLogFile()
	if path == "" {
		u.alert("查看日志文件", "还没有日志文件（程序刚启动）。")
		return
	}
	if _, err := os.Stat(path); err != nil {
		u.alert("查看日志文件", "日志文件不存在："+path)
		return
	}
	// ShellExecute 会等系统关联程序起来，放后台跑，别卡 UI 线程。
	go func() {
		if err := openInExplorer(path); err != nil {
			u.alert("查看日志文件", err.Error())
		}
	}()
}

func (u *UI) quit() {
	if u.quitting {
		return
	}
	u.quitting = true
	u.lblState.SetText("当前状态: 正在退出…")
	for _, btn := range []*walk.PushButton{u.btnPrimary, u.btnReconn, u.btnPortTest, u.btnUpdate, u.btnHide} {
		btn.SetEnabled(false)
	}
	go func() {
		// 先把网络还原干净，再关窗口。退出这条路上网络优先于速度：Shutdown 会等
		// 正在进行的连接/断开收尾，而且还原失败也不再静默放行 —— 否则用户带着
		// 半接管的路由与 DNS 退出，整机断网，而且只有下次启动才知道。
		if err := u.app.Shutdown(); err != nil {
			u.mw.Synchronize(func() {
				ShowMessage("AntApp Link", "退出前还原网络未完全成功："+err.Error()+
					"\n\n建议重新打开客户端，让它自愈或手动断开一次。")
			})
		}
		u.mw.Synchronize(func() {
			u.shutdownComplete = true
			u.mw.Close()
		})
	}()
}

// windowCloseBlocked 只在「已经请求退出、但 Shutdown 还没完成」时为 true。
// 无托盘时第一次点 X 会立即置 quitting，窗口仍留在屏幕上；用户再点一次不能用
// quitting 当放行条件，否则会在路由/DNS 还原完成前销毁窗口并让 main 退出。
func (u *UI) windowCloseBlocked() bool {
	return u.quitting && !u.shutdownComplete
}

// disableTabStop 摘掉控件的 WS_TABSTOP，让它不再被 Windows 选作默认焦点。
func disableTabStop(w win.HWND) {
	const wsTabStop = 0x00010000
	style := win.GetWindowLong(w, win.GWL_STYLE)
	win.SetWindowLong(w, win.GWL_STYLE, style&^wsTabStop)
}

// alert 把错误挂在主窗口上弹出来，而不是变成一个找不到归属的孤立对话框。
func (u *UI) alert(title, msg string) {
	u.mw.Synchronize(func() {
		walk.MsgBox(u.mw, title, msg, walk.MsgBoxIconWarning)
	})
}

// openInExplorer 用 ShellExecute 打开目录。
//
// 不走 explorer.exe：它把目录打开之后经常返回非 0 退出码（实测在 C:\Program Files
// 下必定返回 1），拿退出码当判据就会把「其实已经打开了」报成失败。
// ShellExecute 是 Windows 打开文件/目录的规范入口，成败可信。
func openInExplorer(path string) error {
	file, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	return windows.ShellExecute(0, nil, file, nil, nil, windows.SW_SHOWNORMAL)
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// ensureIconFile 把内嵌的图标释放出来，供 walk 按路径加载。
// 它是从 exe 提取的缓存，放运行时数据目录，不跟配置混在一起。
func ensureIconFile(root, name string, data []byte) (string, error) {
	if len(data) == 0 {
		return "", errors.New("没有内嵌图标数据")
	}
	path := filepath.Join(RuntimeDir(root), name)
	want := sha256.Sum256(data)
	if existing, err := os.ReadFile(path); err == nil && sha256.Sum256(existing) == want {
		return path, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		return "", err
	}
	return path, nil
}
