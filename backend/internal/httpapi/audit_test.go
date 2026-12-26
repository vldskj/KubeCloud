package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

type fakeAudit struct {
	mu      sync.Mutex
	entries []domain.AuditEntry
}

func (f *fakeAudit) StartAudit(_ context.Context, e domain.AuditEntry) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries = append(f.entries, e)
	return int64(len(f.entries)), nil
}

func (f *fakeAudit) FinishAudit(ctx context.Context, id int64, target string, status int, code string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	e := &f.entries[id-1]
	e.TargetID, e.Status, e.ErrorCode = target, status, code
	return nil
}

func (f *fakeAudit) CountAudit(ctx context.Context, e domain.AuditEntry) error {
	id, _ := f.StartAudit(ctx, e)
	return f.FinishAudit(ctx, id, e.TargetID, e.Status, e.ErrorCode)
}

func (f *fakeAudit) take() []domain.AuditEntry {
	f.mu.Lock()
	defer f.mu.Unlock()
	taken := f.entries
	if len(taken) > 0 && taken[len(taken)-1].Status == 0 {
		return slices.Clone(taken) // still running
	}
	f.entries = nil
	return taken
}

func newAuditTest(t *testing.T, inner http.Handler) (accountTest, *fakeAudit) {
	audit := &fakeAudit{}
	return newAccountTest(t, inner, AccountOptions{Audit: audit}), audit
}

func TestEveryChangeIsAudited(t *testing.T) {
	api := NewRouter("test", &fakeCatalogStore{})
	for _, router := range []http.Handler{api, newAccounts(api, newFakeAccounts(t), AccountOptions{Cost: 4}).own} {
		_ = chi.Walk(router.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			route = strings.TrimSuffix(route, "/")
			// These read, but let somebody in.
			lets := strings.HasSuffix(route, "/console/stream") || strings.HasSuffix(route, "/vnc") || strings.HasSuffix(route, "/kubeconfig")
			if route == "/api/v1/auth/login" || method == "GET" && !lets {
				return nil
			}
			a, audit := newAuditTest(t, api)
			a.send("root", method, pathParam.ReplaceAllString(strings.Replace(route, "{projectID}", "mine", 1), "x"), "{")
			got := audit.take()
			if len(got) != 1 || got[0].Action != method+" "+route || got[0].UserID != "root" || got[0].Status == 0 {
				t.Errorf("%s %s: %+v", method, route, got)
			} else if strings.HasPrefix(route, "/api/v1/projects/{projectID}/") && got[0].ProjectID != "mine" {
				t.Errorf("%s %s: project %q", method, route, got[0].ProjectID)
			}
			return nil
		})
	}
}

func TestAuditEntries(t *testing.T) {
	inner := chi.NewRouter()
	inner.Post("/api/v1/projects/{projectID}/vms", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusCreated, map[string]any{"data": map[string]string{"id": "mine-web"}})
	})
	inner.Delete("/api/v1/projects/{projectID}/vms/{vmID}", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusConflict, "BUSY", "busy")
	})
	inner.Get("/api/v1/projects/{projectID}/vms", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
	inner.Delete("/api/v1/projects/{projectID}/vms/{vmID}/cdroms/{index}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	const subnets = "/api/v1/projects/{projectID}/networks/{networkID}/subnets"
	inner.Post(subnets, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusCreated, map[string]any{"data": map[string]string{"id": "mine-net-a"}})
	})
	inner.Post("/api/v1/projects/{projectID}/vms/{vmID}/stop", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusAccepted, map[string]any{"data": map[string]string{"id": "v1"}})
	})
	a, audit := newAuditTest(t, inner)
	const vms = "/api/v1/projects/{projectID}/vms"

	for name, c := range map[string]struct {
		user, method, path string
		want               *domain.AuditEntry
	}{
		"created":         {"member", "POST", "/api/v1/projects/mine/vms?password=hunter2", &domain.AuditEntry{UserID: "member", ProjectID: "mine", Action: "POST " + vms, TargetID: "mine-web", Status: 201}},
		"failed":          {"member", "DELETE", "/api/v1/projects/mine/vms/v1", &domain.AuditEntry{UserID: "member", ProjectID: "mine", Action: "DELETE " + vms + "/{vmID}", TargetID: "v1", Status: 409, ErrorCode: "BUSY"}},
		"of a VM":         {"member", "DELETE", "/api/v1/projects/mine/vms/v1/cdroms/0", &domain.AuditEntry{UserID: "member", ProjectID: "mine", Action: "DELETE " + vms + "/{vmID}/cdroms/{index}", TargetID: "v1/0", Status: 204}},
		"created in one":  {"member", "POST", "/api/v1/projects/mine/networks/net/subnets", &domain.AuditEntry{UserID: "member", ProjectID: "mine", Action: "POST " + subnets, TargetID: "net/mine-net-a", Status: 201}},
		"answers with it": {"member", "POST", "/api/v1/projects/mine/vms/v1/stop", &domain.AuditEntry{UserID: "member", ProjectID: "mine", Action: "POST " + vms + "/{vmID}/stop", TargetID: "v1", Status: 202}},
		"refused change":  {"outsider", "DELETE", "/api/v1/projects/mine/vms/v1", &domain.AuditEntry{UserID: "outsider", ProjectID: "mine", Action: "DELETE " + vms + "/{vmID}", TargetID: "v1", Status: 404, ErrorCode: "PROJECT_NOT_FOUND"}},
		"refused read":    {"outsider", "GET", "/api/v1/projects/mine/vms", &domain.AuditEntry{UserID: "outsider", ProjectID: "mine", Action: "GET " + vms, Status: 404, ErrorCode: "PROJECT_NOT_FOUND"}},
		"admin only":      {"member", "GET", "/api/v1/admin/users", &domain.AuditEntry{UserID: "member", Action: "GET /api/v1/admin/users", Status: 403, ErrorCode: "ADMIN_REQUIRED"}},
		"read":            {"member", "GET", "/api/v1/projects/mine/vms", nil},
		"nobody":          {"", "DELETE", "/api/v1/projects/mine/vms/v1", nil},
		"no such route":   {"member", "POST", "/api/v1/projects/mine/secret-text", nil},
		"long and broken": {"member", "DELETE", "/api/v1/projects/mine/vms/%00%FF" + strings.Repeat("a", 5000), &domain.AuditEntry{UserID: "member", ProjectID: "mine", Action: "DELETE " + vms + "/{vmID}", TargetID: strings.Repeat("a", 200), Status: 409, ErrorCode: "BUSY"}},
	} {
		a.send(c.user, c.method, c.path, `{"password":"hunter2"}`)
		got := audit.take()
		if c.want == nil && len(got) != 0 || c.want != nil && (len(got) != 1 || got[0] != *c.want) {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}
}

func TestLoginsAreAudited(t *testing.T) {
	a, audit := newAuditTest(t, reached)
	for _, c := range []struct {
		id, password, user, code string
		status                   int
	}{
		{"member", testPassword, "member", "", 200},
		{"member", "wrong", "member", "LOGIN_FAILED", 401},
		{"gone", testPassword, "gone", "LOGIN_FAILED", 401},
		{"hunter2", "x", "", "LOGIN_FAILED", 401},
		{"My Password!", "x", "", "LOGIN_FAILED", 401},
	} {
		a.login(c.id, c.password)
		want := domain.AuditEntry{UserID: c.user, Action: "POST /api/v1/auth/login", Status: c.status, ErrorCode: c.code}
		if got := audit.take(); len(got) != 1 || got[0] != want {
			t.Errorf("%s: %+v, want %+v", c.id, got, want)
		}
	}
}

func TestAuditHoldsNoTemporaryPassword(t *testing.T) {
	a, audit := newAuditTest(t, reached)
	w := a.send("root", "POST", "/api/v1/admin/users", `{"id":"minji","displayName":"M","role":"user"}`)
	var made struct {
		Data struct{ TemporaryPassword string }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &made); err != nil || made.Data.TemporaryPassword == "" {
		t.Fatalf("%v: %s", err, w.Body)
	}
	got := audit.take()
	raw, _ := json.Marshal(got)
	if len(got) != 1 || got[0].TargetID != "minji" || strings.Contains(string(raw), made.Data.TemporaryPassword) {
		t.Errorf("%s", raw)
	}
}

// The browser is gone before the change ends, and a console is taken over from the server.
func TestAuditEndsAfterTheRequest(t *testing.T) {
	inner := chi.NewRouter()
	inner.Post("/api/v1/projects/{projectID}/vms", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(202) })
	inner.Get("/api/v1/projects/{projectID}/vms/{vmID}/console/stream", func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\n\r\n"))
		conn.Close()
	})
	a, audit := newAuditTest(t, inner)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := httptest.NewRequest("POST", "/api/v1/projects/mine/vms", nil).WithContext(ctx)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "token-member"})
	a.api.ServeHTTP(httptest.NewRecorder(), r)
	if got := audit.take(); len(got) != 1 || got[0].Status != 202 {
		t.Errorf("cancelled: %+v", got)
	}

	server := httptest.NewServer(a.api)
	r, _ = http.NewRequest("GET", server.URL+"/api/v1/projects/mine/vms/v1/console/stream", nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "token-member"})
	if resp, err := http.DefaultClient.Do(r); err != nil || resp.StatusCode != 101 {
		t.Errorf("console: %v %v", resp, err)
	}
	server.Close()
	var got []domain.AuditEntry
	for range 200 { // nobody waits for a handler that took the connection
		if got = audit.take(); len(got) == 1 && got[0].Status != 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(got) != 1 || got[0].Status != 101 || got[0].TargetID != "v1" {
		t.Errorf("console: %+v", got)
	}
}
