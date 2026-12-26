//go:build !windows

package client

// ncsiProbeReachable 在非 Windows 平台没有 NCSI，不需要探测端点。
func ncsiProbeReachable(string) bool { return false }

// ncsiProbeTarget 在非 Windows 平台没有可改写的探测目标。
func ncsiProbeTarget(string) (string, bool) { return "", false }

// 以下 Windows 系统集成在其他平台都不存在，直接跳过。
func captureNCSIProbeSettings(*Snapshot) {}

func installNCSIProbe(string, Snapshot) error { return nil }

func rollbackNCSIProbe(Snapshot) error { return nil }
