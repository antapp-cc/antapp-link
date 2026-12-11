//go:build windows

package client

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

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
// 这现在是回退路径：正常连接会把探测目标指到隧道网关的自建探针（见
// setNCSIProbeHost），探测照常进行、只是不再走跨境链路。只有探针不可用时
// （服务端旧版本没有它，或 80 被占用）才退回这里，把探测关掉了事。
//
// 关掉它并不理想（微软不建议禁用活动探测），但比让探测反复打 Akamai 失败、
// 任务栏一直挂「无 Internet」小地球要好；断开时按快照记下的原值恢复。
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

const (
	// ncsiProbeHost 是 NCSI 的 HTTP 探测目标；改它比禁用探测更有效：探测照常
	// 进行，只是目标从境外 Akamai 换成了隧道内的自建端点。
	ncsiProbeHost = "ActiveWebProbeHost"

	// 服务端探针与这里必须逐字一致：200 + "Microsoft Connect Test"。
	ncsiProbePath = "/connecttest.txt"
	ncsiProbeBody = "Microsoft Connect Test"
)

// readNCSIProbeHostOrigin 在接管前读当前的探测目标原值。
//
// 返回 origin：nil 表示原本没有这个值（还原时删除）；ok 为 false 表示读取失败，
// 这时不要碰它 —— 读不到就说明没有写的把握。
func readNCSIProbeHostOrigin() (*string, bool) {
	return readNCSIProbeHostOriginAt(ncsiParamsKey)
}

func readNCSIProbeHostOriginAt(keyPath string) (*string, bool) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, keyPath, registry.QUERY_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return nil, true
		}
		return nil, false
	}
	defer k.Close()

	if v, _, err := k.GetStringValue(ncsiProbeHost); err == nil {
		return &v, true
	}
	return nil, true
}

// setNCSIProbeHost 把系统探测目标指到隧道网关上的自建端点。
func setNCSIProbeHost(host string) error {
	return setNCSIProbeHostAt(ncsiParamsKey, host)
}

func setNCSIProbeHostAt(keyPath, host string) error {
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, keyPath, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("打开 NlaSvc 探测参数键: %w", err)
	}
	defer k.Close()
	if err := k.SetStringValue(ncsiProbeHost, host); err != nil {
		return fmt.Errorf("设置 NCSI 探测目标: %w", err)
	}
	return nil
}

// restoreNCSIProbeHost 按接管前记下的原值还原探测目标：原本有值就写回，原本
// 没有就删除该值（删掉等价于系统默认）。断开时必须在 DNS/路由还原之后调用，
// 那时探测已经能走回物理网卡。
func restoreNCSIProbeHost(origin *string) error {
	return restoreNCSIProbeHostAt(ncsiParamsKey, origin)
}

func restoreNCSIProbeHostAt(keyPath string, origin *string) error {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, keyPath, registry.SET_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("打开 NlaSvc 探测参数键: %w", err)
	}
	defer k.Close()

	if origin != nil {
		if err := k.SetStringValue(ncsiProbeHost, *origin); err != nil {
			return fmt.Errorf("还原 NCSI 探测目标: %w", err)
		}
		return nil
	}
	if err := k.DeleteValue(ncsiProbeHost); err != nil && !errors.Is(err, registry.ErrNotExist) {
		return fmt.Errorf("删除 NCSI 探测目标: %w", err)
	}
	return nil
}

// ncsiProbeTarget 从连接码的 gateway 里取出能写进注册表的纯 IPv4 地址。
//
// NCSI 的探测目标不接受「IP:端口」形式（实测 127.0.0.1:18080 探测失败，
// 127.0.0.1 成功）；连接码正常是纯 IP，带端口时在这里去掉端口。
// 解析不出合法 IPv4 就返回 false，调用方按「不用探针」处理。
func ncsiProbeTarget(endpoint string) (string, bool) {
	host := endpoint
	if h, _, err := net.SplitHostPort(endpoint); err == nil {
		host = h
	}
	a, err := netip.ParseAddr(host)
	if err != nil || a.Is6() {
		return "", false
	}
	return a.String(), true
}

// ncsiProbeReachable 确认隧道网关上的 NCSI 探测端点可用。
//
// 探针不在时（服务端旧版本没有它，或 80 被占用）不能把系统探测指过去：那会让
// 所有网络都判成无 Internet，比现状更糟。只有拿到预期内容才改注册表。
func ncsiProbeReachable(endpoint string) bool {
	// 连接码里的 gateway 正常是 IP；先挡掉带路径/特殊字符的值，免得拼出
	// 指向别处的 URL。读不出合法 IP 就当作探针不可用，回退旧做法。
	if _, ok := ncsiProbeTarget(endpoint); !ok {
		return false
	}

	client := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			Proxy: nil, // 探测目标在隧道内，不能绕去系统代理
			DialContext: (&net.Dialer{
				Timeout: 2 * time.Second,
			}).DialContext,
		},
	}
	resp, err := client.Get("http://" + endpoint + ncsiProbePath)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256))
	if err != nil {
		return false
	}
	return strings.Contains(string(body), ncsiProbeBody)
}
