package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// S4.6 第二轮修订：/metrics 恒输出维护成功时间，尚未成功过为 0，成功后为记录的秒。
func TestMaintainSuccessGauge(t *testing.T) {
	s := &Server{}
	if s.maintainSuccess.Load() != 0 {
		t.Fatal("gauge must start at zero")
	}
	if !strings.Contains(metricsBody(s), "# TYPE market_maintain_last_success_unix gauge\nmarket_maintain_last_success_unix 0\n") {
		t.Fatalf("尚未成功时应输出 0：\n%s", metricsBody(s))
	}
	s.NoteMaintainSuccess()
	if s.maintainSuccess.Load() == 0 {
		t.Fatal("gauge must be set after success")
	}
	want := fmt.Sprintf("market_maintain_last_success_unix %d\n", s.maintainSuccess.Load())
	if got := metricsBody(s); strings.Count(got, want) != 1 {
		t.Fatalf("成功后应输出一次 %q：\n%s", want, got)
	}
}

func metricsBody(s *Server) string {
	rec := httptest.NewRecorder()
	s.metrics(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec.Body.String()
}
