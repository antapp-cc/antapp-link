package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestNCSIProbeHandler 守住 NCSI 校验的两个硬条件：路径对、内容一字不差。
// Windows 收到 200 但内容不匹配时会把网络判成「受限」，比直接失败还糟。
func TestNCSIProbeHandler(t *testing.T) {
	h := ncsiProbeHandler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ncsiProbePath, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d，期望 200", rec.Code)
	}
	if body := rec.Body.String(); body != ncsiProbeBody {
		t.Errorf("body = %q，期望 %q", body, ncsiProbeBody)
	}

	// Windows 10 1607 之前的默认路径和期望内容不同；保留兼容入口，避免旧系统
	// 只改 Host 时请求到 404 反而被继续判成「无 Internet」。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ncsiLegacyProbePath, nil))
	if rec.Code != http.StatusOK || rec.Body.String() != ncsiLegacyProbeBody {
		t.Errorf("legacy path status=%d body=%q，期望 200 + %q", rec.Code, rec.Body.String(), ncsiLegacyProbeBody)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/other", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("其他路径 status = %d，期望 404", rec.Code)
	}
}
