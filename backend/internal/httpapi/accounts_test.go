package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
	"golang.org/x/crypto/bcrypt"
)

// fakeAccounts keeps accounts in memory. What the real store refuses is tested with Postgres in internal/store.
type fakeAccounts struct {
	mu       sync.Mutex
	users    map[string]domain.User
	hashes   map[string]string
	sessions map[string]string
	expires  map[string]time.Time
	projects map[string]domain.Project
	members  map[string][]string
	// onLogin and onChange run between reading the password and writing the session or the new password.
	onLogin, onChange func()
}

const testPassword = "correct horse"

func newFakeAccounts(t *testing.T) *fakeAccounts {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(testPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeAccounts{
		users: map[string]domain.User{}, hashes: map[string]string{}, sessions: map[string]string{}, expires: map[string]time.Time{},
		projects: map[string]domain.Project{"mine": {ID: "mine", Name: "Mine"}, "other": {ID: "other", Name: "Other"}},
		members:  map[string][]string{"mine": {"member", "fresh"}},
	}
	for _, u := range []domain.User{
		{ID: "root", Role: "admin"}, {ID: "member", Role: "user"}, {ID: "outsider", Role: "user"},
		{ID: "fresh", Role: "user", MustChangePassword: true}, {ID: "gone", Role: "user", Disabled: true},
	} {
		u.DisplayName = "Name " + u.ID
		s.users[u.ID], s.hashes[u.ID] = u, string(hash)
		s.sessions[hashToken("token-"+u.ID)] = u.ID
	}
	return s
}

func (s *fakeAccounts) locked() func() { s.mu.Lock(); return s.mu.Unlock }

func (s *fakeAccounts) HasUsers(context.Context) (bool, error) {
	defer s.locked()()
	return len(s.users) > 0, nil
}
func (s *fakeAccounts) CreateFirstAdmin(_ context.Context, hash string, mustChange bool) (bool, error) {
	defer s.locked()()
	s.users["admin"] = domain.User{ID: "admin", Role: "admin", MustChangePassword: mustChange}
	s.hashes["admin"] = hash
	return true, nil
}
func (s *fakeAccounts) GetLogin(_ context.Context, id string) (domain.User, string, error) {
	defer s.locked()()
	u, ok := s.users[id]
	if !ok {
		return u, "", storepkg.ErrNotFound
	}
	return u, s.hashes[id], nil
}
func (s *fakeAccounts) CreateSession(_ context.Context, id, hash, token string, expires time.Time) error {
	if s.onLogin != nil {
		s.onLogin()
	}
	defer s.locked()()
	if s.hashes[id] != hash || s.users[id].Disabled {
		return storepkg.ErrNotFound
	}
	s.sessions[token], s.expires[token] = id, expires
	return nil
}
func (s *fakeAccounts) SessionUser(_ context.Context, token string) (domain.User, error) {
	defer s.locked()()
	u, ok := s.users[s.sessions[token]]
	if !ok || u.Disabled {
		return domain.User{}, storepkg.ErrNotFound
	}
	return u, nil
}
func (s *fakeAccounts) DeleteSession(_ context.Context, token string) error {
	defer s.locked()()
	delete(s.sessions, token)
	return nil
}
func (s *fakeAccounts) ResetPassword(_ context.Context, id, hash string) error {
	return s.setPassword(id, "", hash, true, "")
}
func (s *fakeAccounts) ChangePassword(_ context.Context, id, current, hash, keep string) error {
	if s.onChange != nil {
		s.onChange()
	}
	return s.setPassword(id, current, hash, false, keep)
}
func (s *fakeAccounts) setPassword(id, current, hash string, must bool, keep string) error {
	defer s.locked()()
	u, ok := s.users[id]
	if !ok || current != "" && s.hashes[id] != current {
		return storepkg.ErrNotFound
	}
	u.MustChangePassword = must
	s.users[id], s.hashes[id] = u, hash
	for token, owner := range s.sessions {
		if owner == id && token != keep {
			delete(s.sessions, token)
		}
	}
	return nil
}
func (s *fakeAccounts) ListUsers(context.Context) ([]domain.User, error) {
	defer s.locked()()
	var users []domain.User
	for _, u := range s.users {
		users = append(users, u)
	}
	return users, nil
}
func (s *fakeAccounts) CreateUser(_ context.Context, u domain.User, hash string, projects []string) (domain.User, error) {
	defer s.locked()()
	if _, taken := s.users[u.ID]; taken {
		return u, storepkg.ErrUserIDTaken
	}
	u.Projects = []domain.ProjectRef{}
	for _, id := range projects {
		p, ok := s.projects[id]
		if !ok {
			return u, storepkg.ErrNotFound
		}
		u.Projects = append(u.Projects, domain.ProjectRef{ID: id, Name: p.Name})
	}
	u.MustChangePassword = true
	s.users[u.ID], s.hashes[u.ID] = u, hash
	return u, nil
}
func (s *fakeAccounts) UpdateUser(_ context.Context, id string, update domain.UserUpdate) (domain.User, error) {
	defer s.locked()()
	u, ok := s.users[id]
	if !ok {
		return u, storepkg.ErrNotFound
	}
	if id == "root" && (update.Disabled != nil && *update.Disabled || update.Role != nil && *update.Role != "admin") {
		return u, storepkg.ErrLastAdmin
	}
	if update.DisplayName != nil {
		u.DisplayName = *update.DisplayName
	}
	if update.Disabled != nil {
		u.Disabled = *update.Disabled
	}
	if update.Role != nil {
		u.Role = *update.Role
	}
	s.users[id] = u
	return u, nil
}
func (s *fakeAccounts) ListProjects(context.Context) ([]domain.Project, error) {
	return []domain.Project{s.projects["mine"], s.projects["other"]}, nil
}
func (s *fakeAccounts) ListUserProjects(_ context.Context, id string) ([]domain.Project, error) {
	defer s.locked()()
	var projects []domain.Project
	for project, members := range s.members {
		if slices.Contains(members, id) {
			projects = append(projects, s.projects[project])
		}
	}
	return projects, nil
}
func (s *fakeAccounts) CanUseProject(_ context.Context, project, id string, admin bool) (bool, error) {
	defer s.locked()()
	_, exists := s.projects[project]
	return exists && (admin || slices.Contains(s.members[project], id)), nil
}
func (s *fakeAccounts) ListProjectSummaries(context.Context) ([]domain.ProjectSummary, error) {
	return nil, nil
}
func (s *fakeAccounts) GetProjectSummary(_ context.Context, id string) (domain.ProjectSummary, error) {
	defer s.locked()()
	p, ok := s.projects[id]
	if !ok {
		return domain.ProjectSummary{}, storepkg.ErrNotFound
	}
	return domain.ProjectSummary{Project: p, MemberCount: len(s.members[id])}, nil
}
func (s *fakeAccounts) CreateProject(ctx context.Context, id, name, description string) (domain.ProjectSummary, error) {
	s.mu.Lock()
	_, taken := s.projects[id]
	if !taken {
		s.projects[id] = domain.Project{ID: id, Name: name, Description: description}
	}
	s.mu.Unlock()
	if taken {
		return domain.ProjectSummary{}, storepkg.ErrProjectIDTaken
	}
	return s.GetProjectSummary(ctx, id)
}
func (s *fakeAccounts) UpdateProject(ctx context.Context, id string, name, _ *string) (domain.ProjectSummary, error) {
	p, err := s.GetProjectSummary(ctx, id)
	if err == nil && name != nil {
		p.Name = *name
	}
	return p, err
}
func (s *fakeAccounts) ListProjectMembers(context.Context, string) ([]domain.ProjectMember, error) {
	return nil, nil
}
func (s *fakeAccounts) AddProjectMembers(_ context.Context, project string, ids []string) error {
	defer s.locked()()
	for _, id := range ids {
		if _, ok := s.users[id]; !ok {
			return storepkg.ErrNotFound
		}
	}
	s.members[project] = append(s.members[project], ids...)
	return nil
}
func (s *fakeAccounts) RemoveProjectMember(_ context.Context, project, id string) error {
	defer s.locked()()
	i := slices.Index(s.members[project], id)
	if i < 0 {
		return storepkg.ErrNotFound
	}
	s.members[project] = slices.Delete(s.members[project], i, i+1)
	return nil
}

// reached stands for the API behind the gate.
var reached = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })

type accountTest struct {
	t     *testing.T
	store *fakeAccounts
	api   http.Handler
}

func newAccountTest(t *testing.T, inner http.Handler, options AccountOptions) accountTest {
	options.Cost = bcrypt.MinCost
	store := newFakeAccounts(t)
	return accountTest{t, store, WithAccounts(inner, store, options)}
}

// send sends a request as a user, or as nobody when user is empty.
func (a accountTest) send(user, method, target, body string, header ...string) *httptest.ResponseRecorder {
	a.t.Helper()
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	if user != "" {
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "token-" + user})
	}
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	a.api.ServeHTTP(w, r)
	return w
}

func (a accountTest) want(w *httptest.ResponseRecorder, status int, code string) {
	a.t.Helper()
	var body struct{ Error struct{ Code string } }
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if w.Code != status || body.Error.Code != code {
		a.t.Errorf("got %d %q, want %d %q: %s", w.Code, body.Error.Code, status, code, w.Body)
	}
}

func (a accountTest) login(id, password string) *httptest.ResponseRecorder {
	a.t.Helper()
	return a.send("", "POST", "/api/v1/auth/login", fmt.Sprintf(`{"id":%q,"password":%q}`, id, password))
}

// cookie returns the cookie an answer sets.
func (a accountTest) cookie(w *httptest.ResponseRecorder, name string) *http.Cookie {
	a.t.Helper()
	for _, c := range w.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	a.t.Fatalf("no cookie %s in %v", name, w.Result().Cookies())
	return nil
}

var pathParam = regexp.MustCompile(`\{[^}]+\}`)

// Every route of the real API is asked for as everybody. The rules are written down here a second time, so that a new
// route that is open to more people than admins or members fails until it is added.
func TestEveryRouteIsGuarded(t *testing.T) {
	routes, ok := NewRouter("test", &fakeCatalogStore{}).(chi.Routes)
	if !ok {
		t.Fatal("the router cannot be walked")
	}
	a := newAccountTest(t, reached, AccountOptions{})
	public := []string{"GET /healthz", "GET /api/v1/health"}
	everyone := []string{"GET /api/v1/projects", "GET /api/v1/machine-types", "GET /api/v1/machine-types/custom"}
	count, projectRoutes := 0, 0
	err := chi.Walk(routes, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		count++
		name := method + " " + route
		allowed := map[string]bool{"root": true}
		denied := http.StatusForbidden
		switch {
		case slices.Contains(public, name):
			allowed = map[string]bool{"root": true, "": true, "member": true, "outsider": true, "fresh": true}
		case slices.Contains(everyone, name):
			allowed = map[string]bool{"root": true, "member": true, "outsider": true}
		case strings.HasPrefix(route, "/api/v1/projects/{projectID}/"):
			projectRoutes++
			allowed["member"] = true
			denied = http.StatusNotFound
		}
		target := pathParam.ReplaceAllString(strings.Replace(route, "{projectID}", "mine", 1), "x")
		target = strings.TrimSuffix(target, "/") // chi writes the root of a group of routes with one
		for _, user := range []string{"", "outsider", "member", "fresh", "root"} {
			w := a.send(user, method, target, "")
			passed := w.Code == http.StatusTeapot || w.Code == http.StatusOK
			if passed != allowed[user] {
				t.Errorf("%s as %q: %d", name, user, w.Code)
			}
			want := denied
			if user == "" {
				want = http.StatusUnauthorized
			} else if user == "fresh" {
				want = http.StatusForbidden
			}
			if !allowed[user] && w.Code != want {
				t.Errorf("%s as %q: %d, want %d", name, user, w.Code, want)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if count < 60 || projectRoutes < 40 {
		t.Errorf("walked only %d routes, %d of projects", count, projectRoutes)
	}
}

func TestGatePaths(t *testing.T) {
	a := newAccountTest(t, reached, AccountOptions{})
	for _, c := range []struct {
		target string
		status int
		code   string
	}{
		{"/api/v1/projects/mine/virtual-machines", 418, ""},
		{"/api/v1/projects/other/virtual-machines", 404, "PROJECT_NOT_FOUND"},
		{"/api/v1/projects/nope/virtual-machines", 404, "PROJECT_NOT_FOUND"},
		{"/api/v1/projects/mine%2F../other/virtual-machines", 400, "INVALID_PATH"},
		{"/api/v1/projects/mine%2Fx", 400, "INVALID_PATH"},
		{"/api/v1/projects/mine/../other/virtual-machines", 400, "INVALID_PATH"},
		{"/api/v1//admin/images", 400, "INVALID_PATH"},
		{"/api/v1/projects/", 400, "INVALID_PATH"},
		{"/api/v1/admin/users", 403, "ADMIN_REQUIRED"},
		{"/api/v1/something-new", 403, "ADMIN_REQUIRED"},
		{"/api/v1/healthy", 403, "ADMIN_REQUIRED"},
		{"/metrics", 403, "ADMIN_REQUIRED"},
	} {
		w := a.send("member", "GET", c.target, "")
		if w.Code != c.status {
			t.Errorf("%s: %d", c.target, w.Code)
		}
		if c.code != "" {
			a.want(w, c.status, c.code)
		}
	}
	a.want(a.send("root", "GET", "/api/v1/projects/nope/virtual-machines", ""), 404, "PROJECT_NOT_FOUND")
	a.want(a.send("gone", "GET", "/api/v1/projects", ""), 401, "LOGIN_REQUIRED")
	a.want(a.send("fresh", "GET", "/api/v1/projects", ""), 403, "PASSWORD_CHANGE_REQUIRED")
	if w := a.send("fresh", "GET", "/api/v1/auth/me", ""); w.Code != 200 {
		t.Errorf("me before the password change: %d", w.Code)
	}
}

func TestForeignPagesMayNotChangeAnything(t *testing.T) {
	a := newAccountTest(t, reached, AccountOptions{})
	const vms = "/api/v1/projects/mine/virtual-machines"
	a.want(a.send("member", "POST", vms, "", "Origin", "https://evil.example"), 403, "ORIGIN_NOT_ALLOWED")
	a.want(a.send("", "POST", "/api/v1/auth/login", "{}", "Origin", "null"), 403, "ORIGIN_NOT_ALLOWED")
	for _, origin := range []string{"http://example.com", "http://localhost:5173"} { // example.com is httptest's host
		if w := a.send("member", "POST", vms, "", "Origin", origin); w.Code != 418 {
			t.Errorf("%s: %d", origin, w.Code)
		}
	}
	w := a.send("", "OPTIONS", vms, "", "Origin", "http://localhost:5173", "Access-Control-Request-Method", "POST")
	if w.Code != 200 || w.Header().Get("Access-Control-Allow-Origin") != "http://localhost:5173" {
		t.Errorf("preflight: %d %v", w.Code, w.Header())
	}
}

func TestLogin(t *testing.T) {
	now := time.Now()
	a := newAccountTest(t, reached, AccountOptions{SecureCookie: true, Now: func() time.Time { return now }})
	w := a.login("member", testPassword)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"displayName":"Name member"`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	cookie := a.cookie(w, sessionCookie)
	if !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" || !cookie.Expires.IsZero() || len(cookie.Value) < 43 {
		t.Errorf("%+v", cookie)
	}
	if browser := a.cookie(w, browserCookie); !browser.HttpOnly || !browser.Secure || browser.Path != "/api/v1/auth" || browser.MaxAge != 180*24*3600 || strings.Contains(browser.Value, "member") {
		t.Errorf("%+v", browser)
	}
	stored := hashToken(cookie.Value)
	if a.store.sessions[stored] != "member" || a.store.sessions[cookie.Value] != "" || !a.store.expires[stored].Equal(now.Add(8*time.Hour)) {
		t.Error("the session is not stored by its hash for 8 hours")
	}
	w = a.send("", "POST", "/api/v1/auth/login", `{"id":"member","password":"`+testPassword+`","remember":true}`)
	cookie = a.cookie(w, sessionCookie)
	week := now.Add(7 * 24 * time.Hour)
	if cookie.Expires.Unix() != week.Unix() || !a.store.expires[hashToken(cookie.Value)].Equal(week) {
		t.Errorf("remembered until %v", cookie.Expires)
	}

	wrong := a.login("member", "wrong password")
	a.want(wrong, 401, "LOGIN_FAILED")
	for _, w := range []*httptest.ResponseRecorder{a.login("nobody", testPassword), a.login("gone", testPassword), a.login("Not An ID", testPassword)} {
		if w.Code != wrong.Code || !bytes.Equal(w.Body.Bytes(), wrong.Body.Bytes()) {
			t.Errorf("tells apart: %d %s", w.Code, w.Body)
		}
	}

	w = a.send("member", "POST", "/api/v1/auth/logout", "")
	if cookies := w.Result().Cookies(); w.Code != 204 || len(cookies) != 1 || cookies[0].Name != sessionCookie || cookies[0].MaxAge >= 0 { // the browser stays known
		t.Errorf("logout: %d %v", w.Code, w.Result().Cookies())
	}
	a.want(a.send("member", "GET", "/api/v1/auth/me", ""), 401, "LOGIN_REQUIRED")
}

func TestLoginDuringPasswordReset(t *testing.T) {
	a := newAccountTest(t, reached, AccountOptions{})
	a.store.onLogin = func() { _ = a.store.ResetPassword(context.Background(), "member", "another") }
	a.want(a.login("member", testPassword), 401, "LOGIN_FAILED")
}

func TestLoginLock(t *testing.T) {
	now := time.Now()
	a := newAccountTest(t, reached, AccountOptions{Now: func() time.Time { return now }})
	for range 9 {
		a.want(a.login("member", "wrong password"), 401, "LOGIN_FAILED")
	}
	if w := a.login("member", testPassword); w.Code != 200 {
		t.Fatalf("tenth try with the right password: %d", w.Code)
	}
	for range 9 {
		a.want(a.login("member", "wrong password"), 401, "LOGIN_FAILED")
	}
	now = now.Add(4 * time.Minute)
	a.want(a.login("member", "wrong password"), 401, "LOGIN_FAILED")
	a.want(a.login("member", testPassword), 429, "LOGIN_LOCKED")
	a.want(a.login("outsider", "wrong password"), 401, "LOGIN_FAILED")
	now = now.Add(4*time.Minute + 59*time.Second)
	a.want(a.login("member", testPassword), 429, "LOGIN_LOCKED")
	now = now.Add(2 * time.Second)
	if w := a.login("member", testPassword); w.Code != 200 {
		t.Errorf("after the lock: %d", w.Code)
	}
}

// loginFrom logs in with the cookies of a browser and keeps the ones it gets.
func (a accountTest) loginFrom(browser map[string]string, id, password string) *httptest.ResponseRecorder {
	a.t.Helper()
	var cookies []string
	for name, value := range browser {
		cookies = append(cookies, name+"="+value)
	}
	w := a.send("", "POST", "/api/v1/auth/login", fmt.Sprintf(`{"id":%q,"password":%q}`, id, password), "Cookie", strings.Join(cookies, "; "))
	for _, c := range w.Result().Cookies() {
		browser[c.Name] = c.Value
	}
	return w
}

func TestOthersCannotLockOutAKnownBrowser(t *testing.T) {
	a := newAccountTest(t, reached, AccountOptions{})
	mine := map[string]string{}
	if w := a.loginFrom(mine, "member", testPassword); w.Code != 200 || mine[browserCookie] == "" {
		t.Fatalf("first login: %d, cookies %v", w.Code, mine)
	}
	for range 10 {
		a.want(a.login("member", "wrong password"), 401, "LOGIN_FAILED")
	}
	a.want(a.login("member", testPassword), 429, "LOGIN_LOCKED")
	if w := a.loginFrom(mine, "member", testPassword); w.Code != 200 {
		t.Errorf("a known browser while others are locked: %d", w.Code)
	}
	a.want(a.login("member", testPassword), 429, "LOGIN_LOCKED") // that login gives nobody else new tries
	a.want(a.loginFrom(map[string]string{browserCookie: "made.up"}, "member", testPassword), 429, "LOGIN_LOCKED")

	// The cookie is for its user only.
	for range 10 {
		a.want(a.login("outsider", "wrong password"), 401, "LOGIN_FAILED")
	}
	a.want(a.loginFrom(map[string]string{browserCookie: mine[browserCookie]}, "outsider", testPassword), 429, "LOGIN_LOCKED")
	// Nor does it tell whether there is such a user.
	for range 10 {
		a.want(a.loginFrom(map[string]string{browserCookie: mine[browserCookie]}, "nobody", testPassword), 401, "LOGIN_FAILED")
	}
	a.want(a.loginFrom(map[string]string{browserCookie: mine[browserCookie]}, "nobody", testPassword), 429, "LOGIN_LOCKED")
}

// Without a user there is no hash to sign with, and a cookie signed with an empty one must not give new tries: that
// would tell that there is no such user.
func TestNoKnownBrowserOfNobody(t *testing.T) {
	a := newAccountTest(t, reached, AccountOptions{})
	try := func(i int) *httptest.ResponseRecorder {
		forged := browserValue("nobody", "", fmt.Sprintf("nonce%d", i), time.Now().Add(time.Hour))
		return a.loginFrom(map[string]string{browserCookie: forged}, "nobody", testPassword)
	}
	for i := range 10 {
		a.want(try(i), 401, "LOGIN_FAILED")
	}
	a.want(try(10), 429, "LOGIN_LOCKED")
}

func TestKnownBrowsersAreCountedApart(t *testing.T) {
	a := newAccountTest(t, reached, AccountOptions{})
	one, two := map[string]string{}, map[string]string{}
	a.loginFrom(one, "member", testPassword)
	a.loginFrom(two, "member", testPassword)
	for range 20 {
		a.want(a.loginFrom(one, "member", "wrong password"), 401, "LOGIN_FAILED")
	}
	a.want(a.loginFrom(one, "member", testPassword), 429, "LOGIN_LOCKED")
	if w := a.loginFrom(two, "member", testPassword); w.Code != 200 {
		t.Errorf("the other browser: %d", w.Code)
	}
}

func TestKnownBrowserCookies(t *testing.T) {
	now := time.Now()
	a := newAccountTest(t, reached, AccountOptions{Now: func() time.Time { return now }})
	mine := map[string]string{}
	a.loginFrom(mine, "member", testPassword)
	lock := func() {
		for range 10 {
			a.want(a.login("member", "wrong password"), 401, "LOGIN_FAILED")
		}
	}
	login := func(cookies string) *httptest.ResponseRecorder {
		return a.send("", "POST", "/api/v1/auth/login", `{"id":"member","password":"`+testPassword+`"}`, "Cookie", cookies)
	}
	lock()
	good := browserCookie + "=" + mine[browserCookie]
	if w := login(browserCookie + "=planted; " + good); w.Code != 200 {
		t.Errorf("with a planted cookie before the real one: %d", w.Code)
	}
	now = now.Add(browserIsKnown + time.Second)
	lock()
	a.want(login(good), 429, "LOGIN_LOCKED") // kept for longer than it is good for

	for _, w := range []*httptest.ResponseRecorder{a.login("gone", testPassword), a.login("outsider", "wrong password")} {
		if w.Code != 401 || len(w.Result().Cookies()) != 0 {
			t.Errorf("a failed login: %d, cookies %v", w.Code, w.Result().Cookies())
		}
	}
}

func TestKnownBrowserHasALimitToo(t *testing.T) {
	a := newAccountTest(t, reached, AccountOptions{})
	mine := map[string]string{}
	a.loginFrom(mine, "member", testPassword)
	// Its own ten, and then the ten of everybody.
	for range 20 {
		a.want(a.loginFrom(mine, "member", "wrong password"), 401, "LOGIN_FAILED")
	}
	a.want(a.loginFrom(mine, "member", testPassword), 429, "LOGIN_LOCKED")
}

func TestNewPasswordEndsKnownBrowsers(t *testing.T) {
	a := newAccountTest(t, reached, AccountOptions{})
	old := map[string]string{}
	a.loginFrom(old, "member", testPassword)
	w := a.send("member", "PUT", "/api/v1/auth/password", `{"current":"`+testPassword+`","new":"a new password"}`)
	here := map[string]string{}
	for _, c := range w.Result().Cookies() {
		here[c.Name] = c.Value
	}
	if w.Code != 204 || here[browserCookie] == "" {
		t.Fatalf("change: %d, cookies %v", w.Code, here)
	}
	for range 10 {
		a.want(a.login("member", "wrong password"), 401, "LOGIN_FAILED")
	}
	a.want(a.loginFrom(old, "member", "a new password"), 429, "LOGIN_LOCKED")
	if w := a.loginFrom(here, "member", "a new password"); w.Code != 200 {
		t.Errorf("the browser the password was changed in: %d", w.Code)
	}
}

func TestChangePassword(t *testing.T) {
	a := newAccountTest(t, reached, AccountOptions{})
	a.store.sessions[hashToken("elsewhere")] = "fresh"
	change := func(current, next string) *httptest.ResponseRecorder {
		return a.send("fresh", "PUT", "/api/v1/auth/password", fmt.Sprintf(`{"current":%q,"new":%q}`, current, next))
	}
	a.want(change("wrong password", "a new password"), 400, "WRONG_PASSWORD")
	a.want(change(testPassword, "short"), 400, "INVALID_PASSWORD")
	a.want(change(testPassword, testPassword), 400, "SAME_PASSWORD")
	if w := change(testPassword, "a new password"); w.Code != 204 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if w := a.send("fresh", "GET", "/api/v1/projects", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"mine"`) || strings.Contains(w.Body.String(), `"other"`) {
		t.Errorf("projects after the change: %d %s", w.Code, w.Body)
	}
	if a.store.sessions[hashToken("elsewhere")] != "" {
		t.Error("another session is still there")
	}
	if w := a.login("fresh", "a new password"); w.Code != 200 {
		t.Errorf("login: %d", w.Code)
	}
}

func TestResetDuringPasswordChange(t *testing.T) {
	a := newAccountTest(t, reached, AccountOptions{})
	a.store.onChange = func() { _ = a.store.ResetPassword(context.Background(), "member", "from the admin") }
	a.want(a.send("member", "PUT", "/api/v1/auth/password", `{"current":"`+testPassword+`","new":"a new password"}`), 400, "WRONG_PASSWORD")
	if a.store.hashes["member"] != "from the admin" || !a.store.users["member"].MustChangePassword {
		t.Error("the reset was undone")
	}
}

// Failing to log in as somebody does not keep them from changing their password, but guessing it there ends too.
func TestPasswordChangeLock(t *testing.T) {
	a := newAccountTest(t, reached, AccountOptions{})
	for range 10 {
		a.login("member", "wrong password")
	}
	change := func(current string) *httptest.ResponseRecorder {
		return a.send("member", "PUT", "/api/v1/auth/password", `{"current":"`+current+`","new":"a new password"}`)
	}
	if w := change(testPassword); w.Code != 204 {
		t.Errorf("change while the login is locked: %d", w.Code)
	}
	for range 10 {
		a.want(change("wrong password"), 400, "WRONG_PASSWORD")
	}
	a.want(change("a new password"), 429, "LOGIN_LOCKED")
}

func TestLongRequestsEndWithAccess(t *testing.T) {
	open := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "open")
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	})
	for name, lose := range map[string]func(*fakeAccounts){
		"member removed": func(s *fakeAccounts) { _ = s.RemoveProjectMember(context.Background(), "mine", "member") },
		"disabled": func(s *fakeAccounts) {
			yes := true
			_, _ = s.UpdateUser(context.Background(), "member", domain.UserUpdate{Disabled: &yes})
		},
		"logged out": func(s *fakeAccounts) { _ = s.DeleteSession(context.Background(), hashToken("token-member")) },
	} {
		t.Run(name, func(t *testing.T) {
			a := newAccountTest(t, open, AccountOptions{Recheck: 20 * time.Millisecond})
			server := httptest.NewServer(a.api)
			defer server.Close()
			r, _ := http.NewRequest("GET", server.URL+"/api/v1/projects/mine/containers/c/logs", nil)
			r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "token-member"})
			response, err := http.DefaultClient.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			ended := make(chan struct{})
			go func() { _, _ = io.Copy(io.Discard, response.Body); close(ended) }()
			select {
			case <-ended:
				t.Fatal("ended while allowed")
			case <-time.After(100 * time.Millisecond):
			}
			lose(a.store)
			select {
			case <-ended:
			case <-time.After(5 * time.Second):
				t.Fatal("still open")
			}
		})
	}
}

func TestFirstAdminFromEnvironment(t *testing.T) {
	ctx := context.Background()
	s := &fakeAccounts{users: map[string]domain.User{}, hashes: map[string]string{}}
	for _, password := range []string{"", "short"} {
		if err := EnsureFirstAdmin(ctx, s, password, false); err == nil || len(s.users) != 0 {
			t.Errorf("password %q: %v", password, err)
		}
	}
	if err := EnsureFirstAdmin(ctx, s, testPassword, false); err != nil || bcrypt.CompareHashAndPassword([]byte(s.hashes["admin"]), []byte(testPassword)) != nil {
		t.Errorf("%v", err)
	}
	if cost, _ := bcrypt.Cost([]byte(s.hashes["admin"])); cost != 12 {
		t.Errorf("cost %d", cost)
	}
	if err := EnsureFirstAdmin(ctx, s, "", false); err != nil {
		t.Errorf("with users: %v", err)
	}
	if !s.users["admin"].MustChangePassword {
		t.Error("the first admin may keep the password")
	}
}

func TestFirstAdminKeepsPassword(t *testing.T) {
	ctx := context.Background()
	s := &fakeAccounts{users: map[string]domain.User{}, hashes: map[string]string{}}
	if err := EnsureFirstAdmin(ctx, s, "", true); err == nil || len(s.users) != 0 {
		t.Errorf("no password: %v", err)
	}
	if err := EnsureFirstAdmin(ctx, s, "short", true); err != nil || s.users["admin"].MustChangePassword || bcrypt.CompareHashAndPassword([]byte(s.hashes["admin"]), []byte("short")) != nil {
		t.Errorf("%v, %+v", err, s.users["admin"])
	}
}

func TestAdminUsers(t *testing.T) {
	a := newAccountTest(t, reached, AccountOptions{})
	const users = "/api/v1/admin/users"
	for body, code := range map[string]string{
		`{"id":"Bad","displayName":"x","role":"user"}`:                           "INVALID_USER",
		`{"id":"minji","displayName":"  ","role":"user"}`:                        "INVALID_USER",
		`{"id":"minji","displayName":"x","role":"owner"}`:                        "INVALID_USER",
		`{"id":"minji","displayName":"x","role":"user","password":"0123456789"}`: "INVALID_JSON",
	} {
		a.want(a.send("root", "POST", users, body), 400, code)
	}
	a.want(a.send("root", "POST", users, `{"id":"member","displayName":"x","role":"user"}`), 409, "USER_ID_TAKEN")
	a.want(a.send("root", "POST", users, `{"id":"minji","displayName":"x","role":"user","projectIds":["nope"]}`), 404, "PROJECT_NOT_FOUND")

	temporary := func(w *httptest.ResponseRecorder, status int) string {
		t.Helper()
		var body struct {
			Data struct {
				User              domain.User
				TemporaryPassword string
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != status {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		if !regexp.MustCompile(`^[a-zA-Z2-9]{4}(-[a-zA-Z2-9]{4}){2}$`).MatchString(body.Data.TemporaryPassword) {
			t.Errorf("temporary password %q", body.Data.TemporaryPassword)
		}
		return body.Data.TemporaryPassword
	}
	w := a.send("root", "POST", users, `{"id":"minji","displayName":" 김민지 ","role":"user","projectIds":["mine"]}`)
	first := temporary(w, 201)
	if a.store.users["minji"].DisplayName != "김민지" || strings.Contains(w.Body.String(), "$2a$") {
		t.Errorf("%s", w.Body)
	}
	if w := a.login("minji", first); w.Code != 200 || !strings.Contains(w.Body.String(), `"mustChangePassword":true`) {
		t.Errorf("login with the temporary password: %d %s", w.Code, w.Body)
	}
	second := temporary(a.send("root", "POST", users+"/minji/reset-password", ""), 200)
	a.want(a.login("minji", first), 401, "LOGIN_FAILED")
	if w := a.login("minji", second); w.Code != 200 {
		t.Errorf("login after the reset: %d", w.Code)
	}
	a.want(a.send("root", "POST", users+"/nobody/reset-password", ""), 404, "USER_NOT_FOUND")
	a.want(a.send("root", "PATCH", users+"/nobody", `{}`), 404, "USER_NOT_FOUND")
	a.want(a.send("root", "PATCH", users+"/root", `{"disabled":true}`), 409, "LAST_ADMIN")
	a.want(a.send("root", "PATCH", users+"/member", `{"role":"x"}`), 400, "INVALID_USER")
	if w := a.send("root", "PATCH", users+"/member", `{"displayName":"New"}`); w.Code != 200 || a.store.users["member"].DisplayName != "New" {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if w := a.send("root", "GET", users, ""); w.Code != 200 || strings.Contains(w.Body.String(), "$2a$") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func TestAdminProjects(t *testing.T) {
	a := newAccountTest(t, reached, AccountOptions{})
	const projects = "/api/v1/admin/projects"
	if w := a.send("root", "GET", projects, ""); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"data":[]}` {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	a.want(a.send("root", "POST", projects, `{"id":"a-b","name":"x"}`), 400, "INVALID_PROJECT")
	a.want(a.send("root", "POST", projects, `{"id":"web","name":""}`), 400, "INVALID_PROJECT")
	a.want(a.send("root", "POST", projects, `{"id":"mine","name":"x"}`), 409, "PROJECT_ID_TAKEN")
	if w := a.send("root", "POST", projects, `{"id":"web","name":"Web"}`); w.Code != 201 || !strings.Contains(w.Body.String(), `"memberCount":0`) || !strings.Contains(w.Body.String(), `"id":"web"`) {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	a.want(a.send("root", "PATCH", projects+"/web", `{"id":"other"}`), 400, "INVALID_JSON")
	a.want(a.send("root", "GET", projects+"/nope", ""), 404, "PROJECT_NOT_FOUND")
	a.want(a.send("root", "GET", projects+"/nope/members", ""), 404, "PROJECT_NOT_FOUND")
	a.want(a.send("root", "POST", projects+"/web/members", `{"userIds":[]}`), 400, "INVALID_USER")
	a.want(a.send("root", "POST", projects+"/web/members", `{"userIds":["nobody"]}`), 404, "USER_NOT_FOUND")
	if w := a.send("root", "POST", projects+"/web/members", `{"userIds":["outsider"]}`); w.Code != 204 {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if w := a.send("outsider", "GET", "/api/v1/projects/web/virtual-machines", ""); w.Code != 418 {
		t.Errorf("a new member: %d", w.Code)
	}
	if w := a.send("root", "DELETE", projects+"/web/members/outsider", ""); w.Code != 204 {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	a.want(a.send("outsider", "GET", "/api/v1/projects/web/virtual-machines", ""), 404, "PROJECT_NOT_FOUND")
	a.want(a.send("root", "DELETE", projects+"/web/members/outsider", ""), 404, "USER_NOT_FOUND")
}
