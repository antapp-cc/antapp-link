//go:build windows

package client

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/sys/windows/registry"
)

// TestNCSIProbeRoundTrip 验证「读原值 → 临时开启 → 还原」的三种前置状态。
//
// 用临时键而不是真实的 NlaSvc 参数：这个测试不应该改开发机上的系统探测设置，
// 一旦中途失败把 EnableActiveProbing 留在 0，会影响本机的任务栏网络图标。
func TestNCSIProbeRoundTrip(t *testing.T) {
	const testKey = `SOFTWARE\AntAppLinkTest\NcsiParams`
	t.Cleanup(func() {
		_ = registry.DeleteKey(registry.LOCAL_MACHINE, testKey)
		_ = registry.DeleteKey(registry.LOCAL_MACHINE, `SOFTWARE\AntAppLinkTest`)
	})

	readValue := func() (uint32, bool) {
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, testKey, registry.QUERY_VALUE)
		if err != nil {
			return 0, false
		}
		defer k.Close()
		v, _, err := k.GetIntegerValue(enableActiveProbing)
		if err != nil {
			return 0, false
		}
		return uint32(v), true
	}

	cases := []struct {
		name   string
		preset *uint32 // nil = 测试前不写这个值
	}{
		{name: "原本没有该值", preset: nil},
		{name: "原本是 1", preset: u32ptr(1)},
		{name: "原本是 0", preset: u32ptr(0)},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// 每个用例从干净状态开始。
			_ = registry.DeleteKey(registry.LOCAL_MACHINE, testKey)
			k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, testKey, registry.SET_VALUE)
			if err != nil {
				t.Fatalf("建临时键: %v", err)
			}
			if c.preset != nil {
				if err := k.SetDWordValue(enableActiveProbing, *c.preset); err != nil {
					k.Close()
					t.Fatalf("预置原值: %v", err)
				}
			}
			k.Close()

			origin, ok := readNCSIProbeOriginAt(testKey)
			if !ok {
				t.Fatalf("读原值应成功")
			}
			if (origin == nil) != (c.preset == nil) {
				t.Fatalf("origin = %v，期望 %v", fmtPtr(origin), fmtPtr(c.preset))
			}
			if origin != nil && c.preset != nil && *origin != *c.preset {
				t.Fatalf("origin = %d，期望 %d", *origin, *c.preset)
			}

			if err := enableNCSIProbeAt(testKey); err != nil {
				t.Fatalf("开启探测: %v", err)
			}
			if v, ok := readValue(); !ok || v != 1 {
				t.Fatalf("开启后 = %d(ok=%v)，期望 1", v, ok)
			}

			if err := restoreNCSIProbeAt(testKey, origin); err != nil {
				t.Fatalf("还原: %v", err)
			}
			if c.preset == nil {
				if v, ok := readValue(); ok {
					t.Fatalf("还原后仍存在 = %d，期望被删除", v)
				}
			} else {
				v, ok := readValue()
				if !ok {
					t.Fatalf("还原后读不到值")
				}
				if v != *c.preset {
					t.Fatalf("还原后 = %d，期望 %d", v, *c.preset)
				}
			}
		})
	}
}

// TestReadNCSIProbeOriginMissingKey 确认键不存在时按「原本没有该值」处理，
// 且不报错 —— 这时还原会走删除分支，无害。
func TestReadNCSIProbeOriginMissingKey(t *testing.T) {
	const missing = `SOFTWARE\AntAppLinkTest\NoSuchKey`
	_ = registry.DeleteKey(registry.LOCAL_MACHINE, `SOFTWARE\AntAppLinkTest`)

	origin, ok := readNCSIProbeOriginAt(missing)
	if !ok {
		t.Fatalf("键不存在时应返回 ok=true（视为原本没有该值）")
	}
	if origin != nil {
		t.Fatalf("键不存在时 origin 应为 nil，实际 %v", fmtPtr(origin))
	}
	if err := restoreNCSIProbeAt(missing, nil); err != nil {
		t.Fatalf("键不存在时还原应无害返回，实际 %v", err)
	}
}

// TestNewSnapshotArmsNCSI 确认快照在 Capture 阶段就记下了 NCSI 探测状态与目标。
//
// 这是崩溃自愈能正确恢复的前提：Apply 改网络之前的落盘必须已经带着这个标记。
func TestNewSnapshotArmsNCSI(t *testing.T) {
	s := newSnapshot("192.168.1.1", 7, "", "203.0.113.1",
		[]IfaceDNS{{Name: "WLAN", Index: 7}}, NetConfig{Gateway: "10.10.0.1"})
	if !s.NCSIProbeArmed {
		t.Fatalf("快照应在 Capture 阶段就把 NCSI 探测标记为待还原")
	}
	if !s.NCSIProbeHostArmed {
		t.Fatalf("快照应在 Capture 阶段就记下 NCSI 探测目标")
	}
	if !s.NCSIWebPathArmed || !s.NCSIWebContentArmed || !s.NCSIDNSHostArmed || !s.NCSIDNSContentArmed {
		t.Fatalf("快照应在 Capture 阶段就记下 NCSI 路径/内容和 DNS 探测参数")
	}
}

// TestNCSIProbeHostRoundTrip 验证「读原值 → 指到隧道网关 → 还原」的两种前置状态。
func TestNCSIProbeHostRoundTrip(t *testing.T) {
	const testKey = `SOFTWARE\AntAppLinkTest\HostParams`
	t.Cleanup(func() {
		_ = registry.DeleteKey(registry.LOCAL_MACHINE, testKey)
		_ = registry.DeleteKey(registry.LOCAL_MACHINE, `SOFTWARE\AntAppLinkTest`)
	})

	readValue := func() (string, bool) {
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, testKey, registry.QUERY_VALUE)
		if err != nil {
			return "", false
		}
		defer k.Close()
		v, _, err := k.GetStringValue(ncsiProbeHost)
		if err != nil {
			return "", false
		}
		return v, true
	}

	cases := []struct {
		name   string
		preset *string // nil = 测试前不写这个值
	}{
		{name: "原本没有该值", preset: nil},
		{name: "原本是系统默认目标", preset: strptr("www.msftconnecttest.com")},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_ = registry.DeleteKey(registry.LOCAL_MACHINE, testKey)
			k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, testKey, registry.SET_VALUE)
			if err != nil {
				t.Fatalf("建临时键: %v", err)
			}
			if c.preset != nil {
				if err := k.SetStringValue(ncsiProbeHost, *c.preset); err != nil {
					k.Close()
					t.Fatalf("预置原值: %v", err)
				}
			}
			k.Close()

			origin, ok := readNCSIProbeHostOriginAt(testKey)
			if !ok {
				t.Fatalf("读原值应成功")
			}
			if (origin == nil) != (c.preset == nil) {
				t.Fatalf("origin = %v，期望 %v", strPtr(origin), strPtr(c.preset))
			}

			if err := setNCSIProbeHostAt(testKey, "10.10.0.1"); err != nil {
				t.Fatalf("设置探测目标: %v", err)
			}
			if v, ok := readValue(); !ok || v != "10.10.0.1" {
				t.Fatalf("设置后 = %q(ok=%v)，期望 10.10.0.1", v, ok)
			}

			if err := restoreNCSIProbeHostAt(testKey, origin); err != nil {
				t.Fatalf("还原: %v", err)
			}
			if c.preset == nil {
				if v, ok := readValue(); ok {
					t.Fatalf("还原后仍存在 = %q，期望被删除", v)
				}
			} else {
				v, ok := readValue()
				if !ok || v != *c.preset {
					t.Fatalf("还原后 = %q(ok=%v)，期望 %q", v, ok, *c.preset)
				}
			}
		})
	}
}

// 有些电脑的 NCSI 参数被别的工具改过：只改 ActiveWebProbeHost 不够，路径/内容不匹配
// 会让自建探针返回的内容被 Windows 判错。安装时必须把四个字符串参数归一，并在断开时
// 逐个还原（包括原本为 0 的 EnableActiveProbing）。
func TestInstallNCSIProbeNormalizesAllFieldsAndRestores(t *testing.T) {
	const testKey = `SOFTWARE\AntAppLinkTest\FullNcsiParams`
	t.Cleanup(func() {
		_ = registry.DeleteKey(registry.LOCAL_MACHINE, testKey)
		_ = registry.DeleteKey(registry.LOCAL_MACHINE, `SOFTWARE\AntAppLinkTest`)
	})
	_ = registry.DeleteKey(registry.LOCAL_MACHINE, testKey)
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, testKey, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		t.Fatalf("建临时键: %v", err)
	}
	presets := map[string]string{
		ncsiProbeHost:           "old.example",
		ncsiWebProbePathName:    "old-path.txt",
		ncsiWebProbeContentName: "old-body",
		ncsiDNSProbeHostName:    "old-dns.example",
		ncsiDNSProbeContentName: "192.0.2.1",
	}
	for name, val := range presets {
		if err := k.SetStringValue(name, val); err != nil {
			k.Close()
			t.Fatalf("预置 %s: %v", name, err)
		}
	}
	if err := k.SetDWordValue(enableActiveProbing, 0); err != nil {
		k.Close()
		t.Fatalf("预置 EnableActiveProbing: %v", err)
	}
	k.Close()

	snap := Snapshot{NCSIProbeArmed: true, NCSIProbeOrig: u32ptr(0)}
	for _, item := range []struct {
		name string
		flag *bool
		orig **string
	}{
		{ncsiProbeHost, &snap.NCSIProbeHostArmed, &snap.NCSIProbeHostOrig},
		{ncsiWebProbePathName, &snap.NCSIWebPathArmed, &snap.NCSIWebPathOrig},
		{ncsiWebProbeContentName, &snap.NCSIWebContentArmed, &snap.NCSIWebContentOrig},
		{ncsiDNSProbeHostName, &snap.NCSIDNSHostArmed, &snap.NCSIDNSHostOrig},
		{ncsiDNSProbeContentName, &snap.NCSIDNSContentArmed, &snap.NCSIDNSContentOrig},
	} {
		origin, ok := readNCSIStringOriginAt(testKey, item.name)
		if !ok {
			t.Fatalf("读 %s 原值失败", item.name)
		}
		*item.flag = true
		*item.orig = origin
	}

	readString := func(name string) (string, bool) {
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, testKey, registry.QUERY_VALUE)
		if err != nil {
			return "", false
		}
		defer k.Close()
		v, _, err := k.GetStringValue(name)
		return v, err == nil
	}
	readDword := func() (uint32, bool) {
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, testKey, registry.QUERY_VALUE)
		if err != nil {
			return 0, false
		}
		defer k.Close()
		v, _, err := k.GetIntegerValue(enableActiveProbing)
		return uint32(v), err == nil
	}

	if err := installNCSIProbeAt(testKey, "10.10.0.1", snap); err != nil {
		t.Fatalf("安装 NCSI 参数: %v", err)
	}
	want := map[string]string{
		ncsiProbeHost:           "10.10.0.1",
		ncsiWebProbePathName:    ncsiWebProbePathValue,
		ncsiWebProbeContentName: ncsiProbeBody,
		ncsiDNSProbeHostName:    ncsiDNSProbeHostValue,
		ncsiDNSProbeContentName: ncsiDNSProbeContentValue,
	}
	for name, expected := range want {
		if got, ok := readString(name); !ok || got != expected {
			t.Errorf("%s = %q(ok=%v)，期望 %q", name, got, ok, expected)
		}
	}
	if got, ok := readDword(); !ok || got != 1 {
		t.Fatalf("EnableActiveProbing = %d(ok=%v)，连接期间应为 1", got, ok)
	}

	if err := restoreNCSIProbeSettingsAt(testKey, snap); err != nil {
		t.Fatalf("还原 NCSI 字符串参数: %v", err)
	}
	if err := restoreNCSIProbeAt(testKey, snap.NCSIProbeOrig); err != nil {
		t.Fatalf("还原 EnableActiveProbing: %v", err)
	}
	for name, expected := range presets {
		if got, ok := readString(name); !ok || got != expected {
			t.Errorf("还原后 %s = %q(ok=%v)，期望 %q", name, got, ok, expected)
		}
	}
	if got, ok := readDword(); !ok || got != 0 {
		t.Errorf("还原后 EnableActiveProbing = %d(ok=%v)，期望 0", got, ok)
	}
}

// TestNCSIProbeReachable 确认只有拿到预期内容才认为探针可用：内容不对时改成
// 隧道网关会让所有网络判无 Internet，比现状更糟。
func TestNCSIProbeReachable(t *testing.T) {
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, ncsiProbeBody)
	}))
	defer okSrv.Close()
	if !ncsiProbeReachable(strings.TrimPrefix(okSrv.URL, "http://")) {
		t.Fatal("返回预期内容时应判可达")
	}

	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "nope")
	}))
	defer badSrv.Close()
	if ncsiProbeReachable(strings.TrimPrefix(badSrv.URL, "http://")) {
		t.Fatal("内容不匹配时应判不可达")
	}

	// 连接码里的 gateway 不是合法 IP 时不能拼出指向别处的 URL。
	if ncsiProbeReachable("not-an-ip/path") {
		t.Fatal("非法端点应判不可达")
	}
}

// TestNCSIProbeTarget 确保写进注册表的是纯 IPv4：NCSI 不接受带端口的 host，
// 连接码里万一带了端口也要去掉；v6 和非法值一律不用。
func TestNCSIProbeTarget(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"10.10.0.1", "10.10.0.1", true},
		{"10.10.0.1:80", "10.10.0.1", true},
		{"not-an-ip", "", false},
		{"not-an-ip/path", "", false},
		{"::1", "", false},
	}
	for _, c := range cases {
		got, ok := ncsiProbeTarget(c.in)
		if ok != c.ok || got != c.want {
			t.Errorf("ncsiProbeTarget(%q) = %q,%v，期望 %q,%v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func u32ptr(v uint32) *uint32 { return &v }

func strptr(v string) *string { return &v }

func strPtr(p *string) string {
	if p == nil {
		return "nil"
	}
	return *p
}

func fmtPtr(p *uint32) string {
	if p == nil {
		return "nil"
	}
	return fmt.Sprintf("%d", *p)
}
