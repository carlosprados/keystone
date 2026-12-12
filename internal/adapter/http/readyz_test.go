package http

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/carlosprados/keystone/internal/adapter"
)

// TestReadyzAnswersAProbeWithoutAToken: a readiness probe carries no token, so
// /readyz is exempt like /healthz, and the status code is the whole answer.
func TestReadyzAnswersAProbeWithoutAToken(t *testing.T) {
	for _, tc := range []struct {
		name       string
		readiness  adapter.Readiness
		wantStatus int
		wantBody   string
	}{
		{"ready", adapter.Readiness{Ready: true}, http.StatusOK, "ready\n"},
		{"not ready", adapter.Readiness{Reason: "a plan is being applied"}, http.StatusServiceUnavailable, "not ready: a plan is being applied\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := New(Config{Addr: "0.0.0.0:0", Token: "s3cret"}, &mockHandler{readiness: tc.readiness})
			rec := httptest.NewRecorder()
			a.withAuth(a.buildRouter()).ServeHTTP(rec, httptest.NewRequest("GET", "/readyz", nil))
			if rec.Code != tc.wantStatus || rec.Body.String() != tc.wantBody {
				t.Errorf("got %d %q, want %d %q", rec.Code, rec.Body.String(), tc.wantStatus, tc.wantBody)
			}
		})
	}
}
