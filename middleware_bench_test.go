package tenancy

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// BenchmarkMiddlewareVary is what the Vary header costs on a response
// written in many chunks: the headers are merged before the first goes
// out, and a later write cannot change them.
func BenchmarkMiddlewareVary(b *testing.B) {
	chunk := make([]byte, 4096)
	handler := Middleware(Header("X-Tenant-ID"))(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for range 100 {
			_, _ = w.Write(chunk)
		}
	}))
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Tenant-ID", "acme")

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		handler.ServeHTTP(httptest.NewRecorder(), r)
	}
}
