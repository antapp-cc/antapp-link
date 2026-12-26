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
	} else if !errors.Is(err, registry.ErrNotExist) {
		return nil, false
	}
	return nil, true
}

// enableNCSIProbeAt 在连接期间确保 NCSI 主动探测是开的。
//
// 不能走「关主动探测」的捷径：微软明确要求活动探测必须开启，关掉之后 Windows
// 缺少判定依据，任务栏仍可能显示小地球。有些电脑本来就把 EnableActiveProbing
// 设成 0（旧版回退或别的工具改的），必须临时改回 1，断开时再按原值恢复。
func enableNCSIProbeAt(keyPath string) error {
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, keyPath, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("打开 NlaSvc 探测参数键: %w", err)
	}
	defer k.Close()
	if err := k.SetDWordValue(enableActiveProbing, 1); err != nil {
		return fmt.Errorf("开启 NCSI 主动探测: %w", err)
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

	ncsiWebProbePathName    = "ActiveWebProbePath"
	ncsiWebProbeContentName = "ActiveWebProbeContent"
	ncsiDNSProbeHostName    = "ActiveDnsProbeHost"
	ncsiDNSProbeContentName = "ActiveDnsProbeContent"

	// ActiveWebProbePath 注册表值不带前导斜杠；ActiveWebProbeContent 要与服务端响应
	// 完全一致。DNS 探针的固定 A 记录由服务端 dnsmasq 返回。
	ncsiWebProbePathValue    = "connecttest.txt"
	ncsiDNSProbeHostValue    = "dns.msftncsi.com"
	ncsiDNSProbeContentValue = "131.107.255.255"
)

// readNCSIProbeHostOrigin 在接管前读当前的探测目标原值。
//
// 返回 origin：nil 表示原本没有这个值（还原时删除）；ok 为 false 表示读取失败，
// 这时不要碰它 —— 读不到就说明没有写的把握。
func readNCSIProbeHostOrigin() (*string, bool) {
	return readNCSIProbeHostOriginAt(ncsiParamsKey)
}

func readNCSIProbeHostOriginAt(keyPath string) (*string, bool) {
	return readNCSIStringOriginAt(keyPath, ncsiProbeHost)
}

func readNCSIStringOriginAt(keyPath, valueName string) (*string, bool) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, keyPath, registry.QUERY_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return nil, true
		}
		return nil, false
	}
	defer k.Close()

	if v, _, err := k.GetStringValue(valueName); err == nil {
		return &v, true
	} else if !errors.Is(err, registry.ErrNotExist) {
		return nil, false
	}
	return nil, true
}

func setNCSIProbeHostAt(keyPath, host string) error {
	return setNCSIStringAt(keyPath, ncsiProbeHost, host)
}

func setNCSIStringAt(keyPath, valueName, value string) error {
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, keyPath, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("打开 NlaSvc 探测参数键: %w", err)
	}
	defer k.Close()
	if err := k.SetStringValue(valueName, value); err != nil {
		return fmt.Errorf("设置 NCSI 参数 %s: %w", valueName, err)
	}
	return nil
}

func restoreNCSIProbeHostAt(keyPath string, origin *string) error {
	return restoreNCSIStringAt(keyPath, ncsiProbeHost, origin)
}

func restoreNCSIStringAt(keyPath, valueName string, origin *string) error {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, keyPath, registry.SET_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("打开 NlaSvc 探测参数键: %w", err)
	}
	defer k.Close()

	if origin != nil {
		if err := k.SetStringValue(valueName, *origin); err != nil {
			return fmt.Errorf("还原 NCSI 参数 %s: %w", valueName, err)
		}
		return nil
	}
	if err := k.DeleteValue(valueName); err != nil && !errors.Is(err, registry.ErrNotExist) {
		return fmt.Errorf("删除 NCSI 参数 %s: %w", valueName, err)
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

// captureNCSIProbeSettings 在接管前记下所有会被修改的 NCSI 值。只要有一项读失败
// 就不记该项（不写也就无需还原），不能拿零值冒充原值。
func captureNCSIProbeSettings(s *Snapshot) {
	if origin, ok := readNCSIProbeOrigin(); ok {
		s.NCSIProbeArmed, s.NCSIProbeOrig = true, origin
	}
	if origin, ok := readNCSIProbeHostOrigin(); ok {
		s.NCSIProbeHostArmed, s.NCSIProbeHostOrig = true, origin
	}
	if origin, ok := readNCSIStringOriginAt(ncsiParamsKey, ncsiWebProbePathName); ok {
		s.NCSIWebPathArmed, s.NCSIWebPathOrig = true, origin
	}
	if origin, ok := readNCSIStringOriginAt(ncsiParamsKey, ncsiWebProbeContentName); ok {
		s.NCSIWebContentArmed, s.NCSIWebContentOrig = true, origin
	}
	if origin, ok := readNCSIStringOriginAt(ncsiParamsKey, ncsiDNSProbeHostName); ok {
		s.NCSIDNSHostArmed, s.NCSIDNSHostOrig = true, origin
	}
	if origin, ok := readNCSIStringOriginAt(ncsiParamsKey, ncsiDNSProbeContentName); ok {
		s.NCSIDNSContentArmed, s.NCSIDNSContentOrig = true, origin
	}
}

// installNCSIProbe 把四个探测参数写成与自建探针匹配的确定值，并临时打开主动探测。
// 只改快照里记录过原值的项；任何一项失败都返回错误，断开时由快照统一还原。
func installNCSIProbe(target string, s Snapshot) error {
	return installNCSIProbeAt(ncsiParamsKey, target, s)
}

func installNCSIProbeAt(keyPath, target string, s Snapshot) error {
	var errs []error
	if s.NCSIWebPathArmed {
		if err := setNCSIStringAt(keyPath, ncsiWebProbePathName, ncsiWebProbePathValue); err != nil {
			errs = append(errs, err)
		}
	}
	if s.NCSIWebContentArmed {
		if err := setNCSIStringAt(keyPath, ncsiWebProbeContentName, ncsiProbeBody); err != nil {
			errs = append(errs, err)
		}
	}
	if s.NCSIDNSHostArmed {
		if err := setNCSIStringAt(keyPath, ncsiDNSProbeHostName, ncsiDNSProbeHostValue); err != nil {
			errs = append(errs, err)
		}
	}
	if s.NCSIDNSContentArmed {
		if err := setNCSIStringAt(keyPath, ncsiDNSProbeContentName, ncsiDNSProbeContentValue); err != nil {
			errs = append(errs, err)
		}
	}
	if err := setNCSIStringAt(keyPath, ncsiProbeHost, target); err != nil {
		errs = append(errs, err)
	}
	if s.NCSIProbeArmed {
		if err := enableNCSIProbeAt(keyPath); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// restoreNCSIProbeSettings 把连接期间改过的探测参数（Host、路径、内容、DNS）一起
// 还原。断开时必须在 DNS/路由还原之后调用，那时探测已经能走回物理网卡。
func restoreNCSIProbeSettings(s Snapshot) error {
	return restoreNCSIProbeSettingsAt(ncsiParamsKey, s)
}

func restoreNCSIProbeSettingsAt(keyPath string, s Snapshot) error {
	var errs []error
	if s.NCSIWebPathArmed {
		if err := restoreNCSIStringAt(keyPath, ncsiWebProbePathName, s.NCSIWebPathOrig); err != nil {
			errs = append(errs, err)
		}
	}
	if s.NCSIWebContentArmed {
		if err := restoreNCSIStringAt(keyPath, ncsiWebProbeContentName, s.NCSIWebContentOrig); err != nil {
			errs = append(errs, err)
		}
	}
	if s.NCSIDNSHostArmed {
		if err := restoreNCSIStringAt(keyPath, ncsiDNSProbeHostName, s.NCSIDNSHostOrig); err != nil {
			errs = append(errs, err)
		}
	}
	if s.NCSIDNSContentArmed {
		if err := restoreNCSIStringAt(keyPath, ncsiDNSProbeContentName, s.NCSIDNSContentOrig); err != nil {
			errs = append(errs, err)
		}
	}
	if s.NCSIProbeHostArmed {
		if err := restoreNCSIStringAt(keyPath, ncsiProbeHost, s.NCSIProbeHostOrig); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// rollbackNCSIProbe 在预置后发现服务端探针不可用时，只回退 NCSI 参数，不碰路由。
// 快照仍保留到断开，届时 Idempotent 恢复不会产生副作用。
func rollbackNCSIProbe(s Snapshot) error {
	var errs []error
	if err := restoreNCSIProbeSettings(s); err != nil {
		errs = append(errs, err)
	}
	if s.NCSIProbeArmed {
		if err := restoreNCSIProbe(s.NCSIProbeOrig); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
