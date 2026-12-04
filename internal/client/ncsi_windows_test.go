//go:build windows

package client

import (
	"fmt"
	"testing"

	"golang.org/x/sys/windows/registry"
)

// TestNCSIProbeRoundTrip 验证「读原值 → 关闭 → 还原」的三种前置状态。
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

			if err := disableNCSIProbeAt(testKey); err != nil {
				t.Fatalf("关闭探测: %v", err)
			}
			if v, ok := readValue(); !ok || v != 0 {
				t.Fatalf("关闭后 = %d(ok=%v)，期望 0", v, ok)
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

// TestNewSnapshotArmsNCSI 确认快照在 Capture 阶段就记下了 NCSI 探测状态。
//
// 这是崩溃自愈能正确恢复的前提：Apply 改网络之前的落盘必须已经带着这个标记。
func TestNewSnapshotArmsNCSI(t *testing.T) {
	s := newSnapshot("192.168.1.1", 7, "", "203.0.113.1",
		[]IfaceDNS{{Name: "WLAN", Index: 7}}, NetConfig{Gateway: "10.10.0.1"})
	if !s.NCSIProbeArmed {
		t.Fatalf("快照应在 Capture 阶段就把 NCSI 探测标记为待还原")
	}
}

func u32ptr(v uint32) *uint32 { return &v }

func fmtPtr(p *uint32) string {
	if p == nil {
		return "nil"
	}
	return fmt.Sprintf("%d", *p)
}
