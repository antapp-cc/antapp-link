package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeConfig 把一段 JSON 写到临时文件，返回路径。
func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "server.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("写临时配置: %v", err)
	}
	return path
}

// TestForceSingleMemberOnLoad 覆盖核心契约：配置里写几都不算数，加载后一律是 1。
func TestForceSingleMemberOnLoad(t *testing.T) {
	for _, want := range []int{1, 2, 3, 4} {
		t.Run("配置写"+string(rune('0'+want)), func(t *testing.T) {
			path := writeConfig(t, `{"tunnel":{"max_members":`+
				string(rune('0'+want))+`},"pki_dir":"/etc/antapp-link/pki"}`)

			cfg, err := LoadConfig(path)
			if err != nil {
				t.Fatalf("加载: %v", err)
			}
			if cfg.Tunnel.MaxMembers != 1 {
				t.Errorf("配置写 %d 时加载后应为 1，实际 %d", want, cfg.Tunnel.MaxMembers)
			}
			// 原本就不是 1 才需要落盘改写；写 1 的情况配置已经正确。
			if want != 1 && !cfg.NeedsSave() {
				t.Errorf("配置写 %d 时改写过，应标记落盘", want)
			}
			if want == 1 && cfg.NeedsSave() {
				t.Errorf("配置本来就是 1，不该标记落盘")
			}
		})
	}
}

// TestForceSingleMemberTopLevelLegacy 覆盖更早的配置格式：max_members 写在顶层。
func TestForceSingleMemberTopLevelLegacy(t *testing.T) {
	path := writeConfig(t, `{"max_members":3,"pki_dir":"/etc/antapp-link/pki"}`)

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("加载: %v", err)
	}
	if cfg.Tunnel.MaxMembers != 1 {
		t.Errorf("顶层 max_members=3 应改成 1，实际 %d", cfg.Tunnel.MaxMembers)
	}
	if cfg.MaxMembers != 0 {
		t.Errorf("顶层字段并入后应清空，实际 %d", cfg.MaxMembers)
	}
	if !cfg.NeedsSave() {
		t.Errorf("改写过应标记落盘")
	}
}

// TestForceSingleMemberMissingField 覆盖没写 max_members 的配置：沿用默认的单连接。
func TestForceSingleMemberMissingField(t *testing.T) {
	path := writeConfig(t, `{"listen":"0.0.0.0:62233","pki_dir":"/etc/antapp-link/pki"}`)

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("加载: %v", err)
	}
	if cfg.Tunnel.MaxMembers != 1 {
		t.Errorf("缺省时应是 1，实际 %d", cfg.Tunnel.MaxMembers)
	}
	if cfg.NeedsSave() {
		t.Errorf("缺省时就等于默认值，不该标记落盘")
	}
}

// TestForceSingleMemberWritesBack 确认落盘后再加载仍稳定，不会反复改写。
func TestForceSingleMemberWritesBack(t *testing.T) {
	path := writeConfig(t, `{"tunnel":{"max_members":4},"pki_dir":"/etc/antapp-link/pki"}`)

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("加载: %v", err)
	}
	if !cfg.NeedsSave() {
		t.Fatalf("应标记需要落盘")
	}
	if err := SaveConfig(path, cfg); err != nil {
		t.Fatalf("落盘: %v", err)
	}

	again, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("重新加载: %v", err)
	}
	if again.Tunnel.MaxMembers != 1 {
		t.Errorf("落盘后应为 1，实际 %d", again.Tunnel.MaxMembers)
	}
	if again.NeedsSave() {
		t.Errorf("落盘后不该再标记改写")
	}
}

// TestForceSingleMemberValidates 确认改写后的配置能通过校验 —— 不能造出一个
// 服务端拒绝启动的配置。
func TestForceSingleMemberValidates(t *testing.T) {
	path := writeConfig(t, `{"tunnel":{"max_members":4},"pki_dir":"/etc/antapp-link/pki"}`)

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("加载: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("改写后的配置未通过校验: %v", err)
	}
}

// TestSaveConfigForcesSingleMember 确认保存路径也不把多连接写出去：
// 外部拿到一份 MaxMembers>1 的 Config 直接存盘时，文件里必须是 1。
func TestSaveConfigForcesSingleMember(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.json")
	cfg := Default()
	cfg.Tunnel.MaxMembers = 4 // 绕过 LoadConfig，直接构造

	if err := SaveConfig(path, cfg); err != nil {
		t.Fatalf("落盘: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读回: %v", err)
	}
	if !strings.Contains(string(raw), `"max_members": 1`) {
		t.Errorf("落盘后应是 1，实际:\n%s", raw)
	}
}
