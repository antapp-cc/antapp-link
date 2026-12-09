package server

import "testing"

// 默认并行连接数：多连接会把云服带宽聚合打满，按流量计费时成本高于收益，所以
// 默认单连接。
//
// 光改这里还不够 —— invite 不传 --members 时写入连接码的值也要跟着走这个上限，
// 否则服务端默认 1，签出来的码却写着 4。
func TestDefaultMaxMembersIsOne(t *testing.T) {
	cfg := Default()
	if cfg.Tunnel.MaxMembers != 1 {
		t.Errorf("默认 tunnel.max_members = %d，期望 1", cfg.Tunnel.MaxMembers)
	}
}
