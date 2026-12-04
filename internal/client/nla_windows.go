//go:build windows

package client

import (
	"log/slog"
	"os/exec"
	"strings"
	"time"
)

// ensureNlaSvc 确保「网络位置感知」（NlaSvc）服务在运行。
//
// 这个服务停止时 Windows 无法判断网络状态，任务栏会显示「无 Internet」（小地球）
// 图标，而实际网络是通的。客户端本来就以管理员运行，检测到它没跑就直接拉起，
// 免得用户被图标误导（0.4.14 之前踩过一次：服务没启动，图标一直是小地球）。
func ensureNlaSvc(log *slog.Logger) {
	// 托盘程序没有控制台，sc.exe 是控制台程序：不设 CREATE_NO_WINDOW 的话，
	// Windows 会给它新建一个控制台窗口，看起来就是黑框闪一下。
	query := exec.Command("sc.exe", "query", "nlasvc")
	query.SysProcAttr = hiddenProcAttr()
	out, err := query.Output()
	if err != nil {
		return
	}
	if nlaRunning(string(out)) {
		return
	}
	start := exec.Command("sc.exe", "start", "nlasvc")
	start.SysProcAttr = hiddenProcAttr()
	if err := start.Run(); err != nil {
		return
	}
	log.Info("已启动「网络位置感知」服务（任务栏网络图标会恢复正常）")
}

// nlaRunning 解析 `sc query nlasvc` 的输出，判断服务是否在运行。
//
// sc 的状态词（RUNNING/STOPPED）在中文系统上也保持英文，只匹配这一行即可，
// 不依赖前面「STATE」还是「状态」这类本地化文本。
func nlaRunning(out string) bool {
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "RUNNING") {
			return true
		}
	}
	return false
}

// keepNlaSvcAlive 启动时检查一次，之后每小时补一次：NlaSvc 可能在网络变化、
// 系统更新或某些软件操作时被停掉，定期兜底比只在启动时查一次更稳。
//
// 间隔取小时级而不是分钟级：这个服务通常一直是 RUNNING（实测部署至今一次都没
// 需要拉起过），查得再勤也只是白白创建进程；真被停掉时晚一小时恢复任务栏图标
// 没有实际损失 —— 它影响的只是图标显示，不影响能否上网。
func keepNlaSvcAlive(log *slog.Logger) {
	ensureNlaSvc(log)
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for range t.C {
		ensureNlaSvc(log)
	}
}
