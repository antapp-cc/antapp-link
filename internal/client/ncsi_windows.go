//go:build windows

package client

import (
	"errors"
	"fmt"

	"golang.org/x/sys/windows/registry"
)

const (
	// ncsiParamsKey 是 NlaSvc 的 Internet 探测参数。
	ncsiParamsKey = `SYSTEM\CurrentControlSet\Services\NlaSvc\Parameters\Internet`
	// enableActiveProbing 控制 Windows 是否主动探测 Internet 连通性。
	enableActiveProbing = "EnableActiveProbing"
)

// readNCSIProbeOrigin 在接管前读当前的 EnableActiveProbing 原值。
//
// 必须在 Capture 阶段调用，不能等到 Apply：快照是先落盘再改网络的，Apply 时读到
// 的已经是改过的值，崩溃后自愈会「还原成 0」而不是用户原本的设置。
//
// 返回 origin：nil 表示原本没有这个值（还原时删除）；ok 为 false 表示读取失败，
// 这时不要碰它 —— 读不到就说明没有写的把握。
func readNCSIProbeOrigin() (origin *uint32, ok bool) {
	return readNCSIProbeOriginAt(ncsiParamsKey)
}

func readNCSIProbeOriginAt(keyPath string) (origin *uint32, ok bool) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, keyPath, registry.QUERY_VALUE)
	if err != nil {
		// 键不存在 = 系统默认状态，按「原本没有该值」处理。
		if errors.Is(err, registry.ErrNotExist) {
			return nil, true
		}
		return nil, false
	}
	defer k.Close()

	if v, _, err := k.GetIntegerValue(enableActiveProbing); err == nil {
		n := uint32(v)
		return &n, true
	}
	return nil, true
}

// disableNCSIProbe 关掉 Windows 的 NCSI 主动探测。
//
// Windows 靠定期访问 www.msftconnecttest.com 判断「有没有 Internet」。实测该域名
// 解析到 Akamai 的国外节点（23.53.1.68，法国马赛），隧道接管后这个探测要走跨境
// 链路：隧道丢包时 Windows 拿不到应答，任务栏就挂一个「无 Internet」小地球，
// 而实际网络是通的 —— 这正是用户反馈的「有的电脑正常、有的显示小地球」，
// 差别在链路质量而不是机器。
//
// AntApp Link 自己的出网自检（publicProbe，失败会断开并还原网络）比这个图标准，
// 所以接管期间把系统探测关掉；断开时按 readNCSIProbeOrigin 记下的原值恢复。
func disableNCSIProbe() error {
	return disableNCSIProbeAt(ncsiParamsKey)
}

func disableNCSIProbeAt(keyPath string) error {
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, keyPath, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("打开 NlaSvc 探测参数键: %w", err)
	}
	defer k.Close()
	if err := k.SetDWordValue(enableActiveProbing, 0); err != nil {
		return fmt.Errorf("关闭 NCSI 主动探测: %w", err)
	}
	return nil
}

// restoreNCSIProbe 按接管前记下的原值还原探测开关：原本有值就写回，原本没有就
// 删除该值（删掉等价于系统默认的开启状态）。
func restoreNCSIProbe(origin *uint32) error {
	return restoreNCSIProbeAt(ncsiParamsKey, origin)
}

func restoreNCSIProbeAt(keyPath string, origin *uint32) error {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, keyPath, registry.SET_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("打开 NlaSvc 探测参数键: %w", err)
	}
	defer k.Close()

	if origin != nil {
		if err := k.SetDWordValue(enableActiveProbing, *origin); err != nil {
			return fmt.Errorf("还原 NCSI 主动探测: %w", err)
		}
		return nil
	}
	if err := k.DeleteValue(enableActiveProbing); err != nil && !errors.Is(err, registry.ErrNotExist) {
		return fmt.Errorf("删除 NCSI 探测开关: %w", err)
	}
	return nil
}
