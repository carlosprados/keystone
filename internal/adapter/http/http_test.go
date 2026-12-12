package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/carlosprados/keystone/internal/adapter"
	"github.com/carlosprados/keystone/internal/store"
)

// mockHandler implements adapter.CommandHandler for testing.
type mockHandler struct {
	health     *adapter.HealthStatus
	components []store.ComponentInfo
	planStatus *adapter.PlanStatus
	readiness  adapter.Readiness
}

func (m *mockHandler) ApplyPlan(planPath string, dry bool) error       { return nil }
func (m *mockHandler) ApplyPlanContent(content string, dry bool) error { return nil }
func (m *mockHandler) PreviewPlanContent(content string) (*adapter.ApplyDryResult, error) {
	return &adapter.ApplyDryResult{StopOrder: []string{}, StartOrder: []string{"db", "api"}, NoTouch: []string{}}, nil
}
func (m *mockHandler) StopPlan() error                      { return nil }
func (m *mockHandler) GetPlanStatus() *adapter.PlanStatus   { return m.planStatus }
func (m *mockHandler) GetPlanGraph() *adapter.GraphInfo     { return &adapter.GraphInfo{} }
func (m *mockHandler) GetComponents() []store.ComponentInfo { return m.components }
func (m *mockHandler) StopComponent(name string) error      { return nil }
func (m *mockHandler) RestartComponent(name string, wait string, timeout time.Duration) (*adapter.RestartResult, error) {
	return &adapter.RestartResult{Component: name, PID: 1234}, nil
}
func (m *mockHandler) RestartComponentDry(name string) *adapter.RestartDryResult {
	return &adapter.RestartDryResult{StopOrder: []string{}, StartOrder: []string{name}}
}
func (m *mockHandler) AddRecipe(content string, force bool) (string, string, error) {
	return "test", "1.0.0", nil
}
func (m *mockHandler) DeleteRecipe(name, version string) error { return nil }
func (m *mockHandler) ListRecipes() ([]string, error)          { return []string{}, nil }
func (m *mockHandler) GetHealth() *adapter.HealthStatus        { return m.health }
func (m *mockHandler) GetReadiness() adapter.Readiness         { return m.readiness }
func (m *mockHandler) DatasetStates() []adapter.DatasetInfo    { return nil }
func (m *mockHandler) RefreshDatasets()                        {}
func (m *mockHandler) ReconcileNow() (*adapter.ReconcileResult, error) {
	return &adapter.ReconcileResult{Duration: "1ms"}, nil
}

func TestIsLoopbackAddr(t *testing.T) {
	loopback := []string{"127.0.0.1:8080", "localhost:8080", "[::1]:8080"}
	for _, a := range loopback {
		if !isLoopbackAddr(a) {
			t.Errorf("isLoopbackAddr(%q) = false, want true", a)
		}
	}
	notLoopback := []string{":8080", "0.0.0.0:8080", "192.168.1.10:8080", "[::]:8080"}
	for _, a := range notLoopback {
		if isLoopbackAddr(a) {
			t.Errorf("isLoopbackAddr(%q) = true, want false", a)
		}
	}
}

func TestStartRefusesNonLoopbackWithoutToken(t *testing.T) {
	a := New(Config{Addr: "0.0.0.0:0"}, &mockHandler{})
	if err := a.Start(context.Background()); err == nil {
		_ = a.Stop(context.Background())
		t.Fatal("Start on non-loopback without token succeeded, want error")
	}
}

func TestAuthMiddleware(t *testing.T) {
	a := New(Config{Addr: "0.0.0.0:0", Token: "s3cret"}, &mockHandler{})
	handler := a.withAuth(a.buildRouter())

	// No token -> 401 on a protected route.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/components", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("no token: status = %d, want 401", rec.Code)
	}

	// Wrong token -> 401.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/v1/components", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong token: status = %d, want 401", rec.Code)
	}

	// Correct token -> allowed (200).
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/v1/components", nil)
	req.Header.Set("Authorization", "Bearer s3cret")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("correct token: status = %d, want 200", rec.Code)
	}

	// /healthz is exempt even without a token.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	if rec.Code == http.StatusUnauthorized {
		t.Error("/healthz should be exempt from auth")
	}
}

func TestPlanApplyRejectsPlanPath(t *testing.T) {
	a := New(Config{Addr: ":0"}, &mockHandler{})
	router := a.buildRouter()

	body := strings.NewReader(`{"planPath":"/etc/secret-plan.toml","dry":true}`)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/plan/apply", body))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("planPath body: status = %d, want 400", rec.Code)
	}
}

// TestADryApplyAnswersWithTheReconcile: issue #110. A dry run answers 200 with
// the reconcile, where a real apply answers 202 with no body.
func TestADryApplyAnswersWithTheReconcile(t *testing.T) {
	router := New(Config{Addr: ":0"}, &mockHandler{}).buildRouter()

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/plan/apply?dry=true", strings.NewReader("[[components]]")))
	if rec.Code != http.StatusOK {
		t.Fatalf("dry run: status = %d, want 200 (%s)", rec.Code, rec.Body)
	}
	var got adapter.ApplyDryResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("dry run body %q: %v", rec.Body, err)
	}
	if len(got.StartOrder) != 2 || got.StartOrder[0] != "db" || got.NoTouch == nil {
		t.Errorf("dry run body = %+v", got)
	}

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/plan/apply", strings.NewReader("[[components]]")))
	if rec.Code != http.StatusAccepted || rec.Body.Len() != 0 {
		t.Errorf("real apply: status = %d, body %q; want 202 and empty", rec.Code, rec.Body)
	}
}

func TestAdapter_RejectsOversizedBody(t *testing.T) {
	t.Setenv("KEYSTONE_MAX_REQUEST_BYTES", "16")
	a := New(Config{Addr: ":0"}, &mockHandler{})
	router := a.buildRouter()

	big := strings.NewReader(strings.Repeat("A", 1024))
	req := httptest.NewRequest("POST", "/v1/recipes", big)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: status = %d, want %d", rec.Code, http.StatusRequestEntityTooLarge)
	}
}

func TestAdapter_Name(t *testing.T) {
	a := New(Config{Addr: ":0"}, &mockHandler{})
	if a.Name() != "http" {
		t.Errorf("expected name 'http', got %q", a.Name())
	}
}

func TestAdapter_Healthz(t *testing.T) {
	handler := &mockHandler{
		health: &adapter.HealthStatus{
			Status:  "ok",
			Uptime:  "1m0s",
			Closed:  false,
			TimeUTC: "2024-01-01T00:00:00Z",
		},
	}
	a := New(Config{Addr: ":0"}, handler)
	router := a.buildRouter()

	req := httptest.NewRequest("GET", "/healthz", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", rec.Code)
	}

	var resp adapter.HealthStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if resp.Status != "ok" {
		t.Errorf("expected status 'ok', got %q", resp.Status)
	}
}

func TestAdapter_Components(t *testing.T) {
	handler := &mockHandler{
		components: []store.ComponentInfo{
			{Name: "test", State: "running", PID: 1234},
		},
	}
	a := New(Config{Addr: ":0"}, handler)
	router := a.buildRouter()

	req := httptest.NewRequest("GET", "/v1/components", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", rec.Code)
	}

	var resp []store.ComponentInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if len(resp) != 1 || resp[0].Name != "test" {
		t.Errorf("unexpected components: %+v", resp)
	}
}

func TestAdapter_PlanStatus(t *testing.T) {
	handler := &mockHandler{
		planStatus: &adapter.PlanStatus{
			PlanPath: "test.toml",
			Status:   "running",
		},
	}
	a := New(Config{Addr: ":0"}, handler)
	router := a.buildRouter()

	req := httptest.NewRequest("GET", "/v1/plan/status", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", rec.Code)
	}

	var resp adapter.PlanStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if resp.Status != "running" {
		t.Errorf("expected status 'running', got %q", resp.Status)
	}
}

func TestAdapter_StartStop(t *testing.T) {
	handler := &mockHandler{
		health: &adapter.HealthStatus{Status: "ok"},
	}
	a := New(Config{Addr: "127.0.0.1:18080"}, handler)

	ctx := context.Background()
	if err := a.Start(ctx); err != nil {
		t.Fatalf("failed to start adapter: %v", err)
	}

	// Give server time to start
	time.Sleep(50 * time.Millisecond)

	// Test that the server is responding
	resp, err := http.Get("http://127.0.0.1:18080/healthz")
	if err != nil {
		t.Fatalf("failed to GET /healthz: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp.StatusCode)
	}

	// Stop the server
	if err := a.Stop(ctx); err != nil {
		t.Errorf("failed to stop adapter: %v", err)
	}
}
