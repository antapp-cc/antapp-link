//go:build windows

package setup

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows/registry"
)

func TestReleaseClientFreshInstall(t *testing.T) {
	dst := filepath.Join(t.TempDir(), AppExeName)

	if err := releaseClient(dst, []byte("new")); err != nil {
		t.Fatalf("releaseClient: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != "new" {
		t.Errorf("装完 dst 内容 = %q (err=%v), want \"new\"", got, err)
	}
	if _, err := os.Stat(dst + ".tmp"); !os.IsNotExist(err) {
		t.Error("临时文件该被改名成 dst，不该留下")
	}
}

// 写新文件失败时旧版必须改回原名：用户手上不能既没有旧版也没有新版。
func TestReleaseClientRollsBackWhenWriteFails(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, AppExeName)
	if err := os.WriteFile(dst, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	// 临时文件名被目录占住，写新文件必然失败
	if err := os.Mkdir(dst+".tmp", 0o755); err != nil {
		t.Fatal(err)
	}

	err := releaseClient(dst, []byte("new"))
	if err == nil {
		t.Fatal("写不进去时必须报错")
	}

	got, rerr := os.ReadFile(dst)
	if rerr != nil {
		t.Fatalf("回滚后应该还能读到旧版: %v", rerr)
	}
	if string(got) != "old" {
		t.Errorf("失败后 dst 内容 = %q, want \"old\"", got)
	}
	if _, err := os.Stat(dst + ".old"); !os.IsNotExist(err) {
		t.Error("回滚后不该还留着 .old")
	}
}

func TestReleaseClientOverwritesExistingInstall(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, AppExeName)
	for file, body := range map[string]string{
		dst:          "old",
		dst + ".old": "上一次安装留下的垃圾",
	} {
		if err := os.WriteFile(file, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := releaseClient(dst, []byte("new")); err != nil {
		t.Fatalf("releaseClient: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != "new" {
		t.Errorf("装完 dst 内容 = %q (err=%v), want \"new\"", got, err)
	}
	if _, err := os.Stat(dst + ".old"); !os.IsNotExist(err) {
		t.Error("装成功后不该留下 .old")
	}
}

// TestSyncUninstallVersion 验证「应用和功能」里的版本号能跟着实际程序版本更新，
// 同时不动安装目录、图标这些由安装器维护的字段。
func TestSyncUninstallVersion(t *testing.T) {
	// 用独立根，避免和 client 包的 ncsi 测试共用父键：go test ./... 是包级并行，
	// 一边删父键会把另一边的临时键一起端掉。
	const root = `SOFTWARE\AntAppLinkTestSetup`
	const testKey = root + `\Uninstall`
	t.Cleanup(func() {
		_ = registry.DeleteKey(registry.LOCAL_MACHINE, testKey)
		_ = registry.DeleteKey(registry.LOCAL_MACHINE, root)
	})

	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, testKey, registry.WRITE)
	if err != nil {
		t.Fatalf("建临时卸载项: %v", err)
	}
	preset := map[string]string{
		"DisplayVersion":  "0.4.17",
		"DisplayIcon":     `C:\Program Files\AntApp Link\antapp-link.exe`,
		"InstallLocation": `C:\Program Files\AntApp Link`,
	}
	for name, v := range preset {
		if err := k.SetStringValue(name, v); err != nil {
			k.Close()
			t.Fatalf("预置 %s: %v", name, err)
		}
	}
	k.Close()

	if err := syncUninstallVersionAt(testKey, "0.4.18"); err != nil {
		t.Fatalf("同步版本号: %v", err)
	}

	k, err = registry.OpenKey(registry.LOCAL_MACHINE, testKey, registry.QUERY_VALUE)
	if err != nil {
		t.Fatalf("读回临时卸载项: %v", err)
	}
	defer k.Close()

	if v, _, _ := k.GetStringValue("DisplayVersion"); v != "0.4.18" {
		t.Errorf("DisplayVersion = %q，期望 %q", v, "0.4.18")
	}
	// 程序被复制到别处运行时，不能把安装信息带到那个目录，否则卸载会删错地方。
	if v, _, _ := k.GetStringValue("InstallLocation"); v != preset["InstallLocation"] {
		t.Errorf("InstallLocation = %q，应保持不变", v)
	}
	if v, _, _ := k.GetStringValue("DisplayIcon"); v != preset["DisplayIcon"] {
		t.Errorf("DisplayIcon = %q，应保持不变", v)
	}
}

// TestSyncUninstallVersionMissingKey 确认没有卸载项（单文件/绿色运行）时什么都不做，
// 更不能凭空创建一条把便携运行登记进「应用和功能」。
func TestSyncUninstallVersionMissingKey(t *testing.T) {
	const root = `SOFTWARE\AntAppLinkTestSetup`
	const missing = root + `\NoSuchUninstall`
	_ = registry.DeleteKey(registry.LOCAL_MACHINE, root)

	if err := syncUninstallVersionAt(missing, "0.4.18"); err != nil {
		t.Fatalf("键不存在时应静默跳过，实际 %v", err)
	}
	if _, err := registry.OpenKey(registry.LOCAL_MACHINE, missing, registry.QUERY_VALUE); err == nil {
		t.Error("键不存在时不该创建卸载项")
	}
}
