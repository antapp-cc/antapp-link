//go:build !windows

package client

// readNCSIProbeOrigin 在非 Windows 平台没有对应的系统探测：ok=false 表示「不要动它」。
func readNCSIProbeOrigin() (*uint32, bool) { return nil, false }

// disableNCSIProbe 在非 Windows 平台无事可做。
func disableNCSIProbe() error { return nil }

// restoreNCSIProbe 在非 Windows 平台无事可做。
func restoreNCSIProbe(*uint32) error { return nil }
