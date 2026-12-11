//go:build !windows

package client

// readNCSIProbeOrigin 在非 Windows 平台没有对应的系统探测：ok=false 表示「不要动它」。
func readNCSIProbeOrigin() (*uint32, bool) { return nil, false }

// disableNCSIProbe 在非 Windows 平台无事可做。
func disableNCSIProbe() error { return nil }

// restoreNCSIProbe 在非 Windows 平台无事可做。
func restoreNCSIProbe(*uint32) error { return nil }

// readNCSIProbeHostOrigin 在非 Windows 平台没有对应的系统探测：ok=false 表示「不要动它」。
func readNCSIProbeHostOrigin() (*string, bool) { return nil, false }

// setNCSIProbeHost 在非 Windows 平台无事可做。
func setNCSIProbeHost(string) error { return nil }

// restoreNCSIProbeHost 在非 Windows 平台无事可做。
func restoreNCSIProbeHost(*string) error { return nil }

// ncsiProbeReachable 在非 Windows 平台没有 NCSI，不需要探测端点。
func ncsiProbeReachable(string) bool { return false }

// ncsiProbeTarget 在非 Windows 平台没有可改写的探测目标。
func ncsiProbeTarget(string) (string, bool) { return "", false }
