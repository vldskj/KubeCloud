package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/cors"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
	"golang.org/x/crypto/bcrypt"
)

const (
	sessionCookie  = "fjord_session"
	sessionLasts   = 8 * time.Hour
	rememberedFor  = 7 * 24 * time.Hour
	passwordCost   = 12
	accountMaxBody = 64 << 10
	hashingWait    = 10 * time.Second
)

type AccountStore interface {
	HasUsers(ctx context.Context) (bool, error)
	CreateFirstAdmin(ctx context.Context, passwordHash string, mustChange bool) (bool, error)
	GetLogin(ctx context.Context, id string) (domain.User, string, error)
	CreateSession(ctx context.Context, userID, passwordHash, tokenHash string, expiresAt time.Time) error
	SessionUser(ctx context.Context, tokenHash string) (domain.User, error)
	DeleteSession(ctx context.Context, tokenHash string) error
	ResetPassword(ctx context.Context, userID, passwordHash string) error
	ChangePassword(ctx context.Context, userID, currentHash, passwordHash, keepSession string) error
	ListUsers(ctx context.Context) ([]domain.User, error)
	CreateUser(ctx context.Context, user domain.User, passwordHash string, projectIDs []string) (domain.User, error)
	UpdateUser(ctx context.Context, id string, update domain.UserUpdate) (domain.User, error)
	DeleteUser(ctx context.Context, id string) error
	ListProjects(ctx context.Context) ([]domain.Project, error)
	ListUserProjects(ctx context.Context, userID string) ([]domain.Project, error)
	CanUseProject(ctx context.Context, projectID, userID string, admin bool) (bool, error)
	ListProjectSummaries(ctx context.Context) ([]domain.ProjectSummary, error)
	GetProjectSummary(ctx context.Context, id string) (domain.ProjectSummary, error)
	CreateProject(ctx context.Context, id, name, description string) (domain.ProjectSummary, error)
	UpdateProject(ctx context.Context, id string, name, description *string) (domain.ProjectSummary, error)
	DeleteProject(ctx context.Context, id string, inCluster func() error) (domain.ProjectContents, error)
	ListProjectMembers(ctx context.Context, projectID string) ([]domain.ProjectMember, error)
	AddProjectMembers(ctx context.Context, projectID string, userIDs []string) error
	RemoveProjectMember(ctx context.Context, projectID, userID string) error
}

type AccountOptions struct {
	// SecureCookie keeps browsers from sending the session over plain HTTP.
	SecureCookie bool
	// Recheck is how often a request that goes on, such as a console, is checked again. 0 is a minute.
	Recheck time.Duration
	Now     func() time.Time
	// ProjectLeftovers names what a project still has in the cluster; nil is for an API without one.
	ProjectLeftovers func(ctx context.Context, projectID string) ([]string, error)
	// BodyWait is how long a change waits for more of its body; 0 is a minute.
	BodyWait time.Duration
	// Cost is bcrypt's; 0 is 12. Tests take less.
	Cost int
	// Audit keeps who did what. Without it nothing is kept.
	Audit AuditStore
}

type accounts struct {
	api     http.Handler
	own     http.Handler
	store   AccountStore
	options AccountOptions
	// lock counts failed logins, and changeLock wrong current passwords: who fails to log in as somebody must not
	// keep them from changing their password.
	lock       *loginLock
	changeLock *loginLock
	// hashing limits how many passwords are checked at once, as each takes a core for a good part of a second.
	hashing chan struct{}
	changes projectChanges
	// nobody is checked against when there is no such user, so that the answer takes as long.
	nobody []byte
}

// WithAccounts puts login and permissions in front of api. A route api gains is open to members when it is under
// /api/v1/projects/{projectID}/ and otherwise only to admins, until it is let through here.
func WithAccounts(api http.Handler, store AccountStore, options AccountOptions) http.Handler {
	return cors.Handler(devCORS)(ownPagesForChanges(http.HandlerFunc(newAccounts(api, store, options).serve)))
}

func newAccounts(api http.Handler, store AccountStore, options AccountOptions) *accounts {
	if options.BodyWait == 0 {
		options.BodyWait = time.Minute
	}
	if options.Recheck == 0 {
		options.Recheck = time.Minute
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.Cost == 0 {
		options.Cost = passwordCost
	}
	nobody, err := bcrypt.GenerateFromPassword([]byte(rand.Text()), options.Cost)
	if err != nil {
		panic(err) // only for a cost out of range
	}
	a := &accounts{
		api: api, store: store, options: options, nobody: nobody,
		lock:       newLoginLock(options.Now),
		changeLock: newLoginLock(options.Now),
		hashing:    make(chan struct{}, 4),
	}
	router := chi.NewRouter()
	router.Post("/api/v1/auth/login", a.login)
	router.Post("/api/v1/auth/logout", a.logout)
	router.Get("/api/v1/auth/me", a.me)
	router.Put("/api/v1/auth/password", a.changePassword)
	router.Get("/api/v1/projects", a.projects)
	a.registerAdmin(router)
	a.own = router
	return a
}

// ownPagesForChanges refuses changes asked for by a page of another site.
func ownPagesForChanges(next http.Handler) http.Handler {
	checked := ownPages(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		checked.ServeHTTP(w, r)
	})
}

type accountKey struct{}

type currentAccount struct {
	user      domain.User
	tokenHash string
}

// CurrentUser is who sent the request.
func CurrentUser(ctx context.Context) (domain.User, bool) {
	account, ok := ctx.Value(accountKey{}).(currentAccount)
	return account.user, ok
}

func (a *accounts) serve(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	// What is decided here from the path must be what the router behind it sees, so there is one way to write a path.
	if r.URL.RawPath != "" || path.Clean(p) != p {
		writeError(w, http.StatusBadRequest, "INVALID_PATH", "the path is not in its plain form")
		return
	}
	switch {
	case p == "/healthz" || p == "/api/v1/health":
		a.api.ServeHTTP(w, r)
		return
	case p == "/api/v1/auth/login":
		a.auditLogin(w, r, a.own.ServeHTTP)
		return
	}

	account, err := a.authenticate(r)
	if errors.Is(err, storepkg.ErrNotFound) {
		writeError(w, http.StatusUnauthorized, "LOGIN_REQUIRED", "log in first")
		return
	}
	if err != nil {
		accountsUnavailable(w, "read session", err)
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), accountKey{}, account))
	a.audited(w, r, account.user, func(w http.ResponseWriter, r *http.Request) { a.serveUser(w, r, account) })
}

// serveUser serves what somebody logged in asks for, if they may have it.
func (a *accounts) serveUser(w http.ResponseWriter, r *http.Request, account currentAccount) {
	p := r.URL.Path
	if under(p, "/api/v1/auth") {
		a.own.ServeHTTP(w, r)
		return
	}
	user := account.user
	if user.MustChangePassword {
		writeError(w, http.StatusForbidden, "PASSWORD_CHANGE_REQUIRED", "change the temporary password first")
		return
	}
	if rest, ok := strings.CutPrefix(p, "/api/v1/projects/"); ok {
		projectID, _, _ := strings.Cut(rest, "/")
		can, err := a.store.CanUseProject(r.Context(), projectID, user.ID, user.IsAdmin())
		if err != nil {
			accountsUnavailable(w, "check project", err)
			return
		}
		if !can {
			writeError(w, http.StatusNotFound, "PROJECT_NOT_FOUND", "project was not found")
			return
		}
		a.whileAllowed(w, r, projectID, account)
		return
	}
	forEveryone := r.Method == http.MethodGet && (p == "/api/v1/projects" || p == "/api/v1/machine-types" || p == "/api/v1/machine-types/custom")
	if !forEveryone && !user.IsAdmin() {
		writeError(w, http.StatusForbidden, "ADMIN_REQUIRED", "only admins may do this")
		return
	}
	if p == "/api/v1/projects" || under(p, "/api/v1/admin/users") || under(p, "/api/v1/admin/projects") {
		a.own.ServeHTTP(w, r)
		return
	}
	a.api.ServeHTTP(w, r)
}

func under(p, base string) bool { return p == base || strings.HasPrefix(p, base+"/") }

// authenticate says who sent a request, or ErrNotFound. Another way to log in, such as OIDC, would go here.
func (a *accounts) authenticate(r *http.Request) (currentAccount, error) {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return currentAccount{}, storepkg.ErrNotFound
	}
	hash := hashToken(cookie.Value)
	user, err := a.store.SessionUser(r.Context(), hash)
	return currentAccount{user, hash}, err
}

// whileAllowed serves a project's request. Consoles and logs stay open for hours, so reading requests are cancelled
// when the session ends or the user leaves the project. Changes always run to their end.
func (a *accounts) whileAllowed(w http.ResponseWriter, r *http.Request, projectID string, account currentAccount) {
	if r.Method != http.MethodGet {
		done, ok := a.changes.begin(projectID)
		if !ok {
			projectBusy(w)
			return
		}
		defer done()
		// Again, now that nobody can delete it: it may have been deleted since.
		can, err := a.store.CanUseProject(r.Context(), projectID, account.user.ID, account.user.IsAdmin())
		if err != nil {
			accountsUnavailable(w, "check project", err)
			return
		}
		if !can {
			writeError(w, http.StatusNotFound, "PROJECT_NOT_FOUND", "project was not found")
			return
		}
		r.Body = &timedBody{r.Body, http.NewResponseController(w), a.options.BodyWait}
		a.api.ServeHTTP(w, r)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		ticker := time.NewTicker(a.options.Recheck)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			user, err := a.store.SessionUser(ctx, account.tokenHash)
			can := err == nil
			if can {
				can, err = a.store.CanUseProject(ctx, projectID, user.ID, user.IsAdmin())
			}
			if err != nil && !errors.Is(err, storepkg.ErrNotFound) {
				continue // the database is away for a moment
			}
			if !can {
				cancel()
				return
			}
		}
	}()
	a.api.ServeHTTP(w, r.WithContext(ctx))
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func accountsUnavailable(w http.ResponseWriter, what string, err error) {
	log.Printf("%s: %v", what, err)
	writeError(w, http.StatusInternalServerError, "ACCOUNTS_UNAVAILABLE", "accounts could not be read or changed")
}

// readAccountBody answers and returns false when the body is not what is expected.
func readAccountBody(w http.ResponseWriter, r *http.Request, into any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, accountMaxBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", "request body must be valid JSON with known fields")
		return false
	}
	return true
}

// startHashing waits for a turn to check or make a password, and answers and returns false when there is none soon.
// Every turn has to be ended with doneHashing.
func (a *accounts) startHashing(w http.ResponseWriter, r *http.Request) bool {
	timeout := time.NewTimer(hashingWait)
	defer timeout.Stop()
	select {
	case a.hashing <- struct{}{}:
		return true
	case <-timeout.C:
	case <-r.Context().Done():
	}
	writeError(w, http.StatusServiceUnavailable, "LOGIN_BUSY", "too many logins at the moment, try again shortly")
	return false
}

func (a *accounts) doneHashing() { <-a.hashing }

func matches(hash []byte, password string) bool {
	return bcrypt.CompareHashAndPassword(hash, []byte(password)) == nil
}

func (a *accounts) hash(password string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), a.options.Cost)
	return string(hash), err
}

func loginLocked(w http.ResponseWriter) {
	writeError(w, http.StatusTooManyRequests, "LOGIN_LOCKED", "too many failed attempts, try again in 5 minutes")
}

func (a *accounts) login(w http.ResponseWriter, r *http.Request) {
	var request struct {
		ID       string `json:"id"`
		Password string `json:"password"`
		Remember bool   `json:"remember"`
	}
	if !readAccountBody(w, r, &request) {
		return
	}
	failed := func() {
		writeError(w, http.StatusUnauthorized, "LOGIN_FAILED", "the id or the password is wrong")
	}
	if domain.CheckUserID(request.ID) != nil {
		failed() // there is no such user, and the lock need not remember it
		return
	}
	// The turn comes first, so that no more IDs are remembered than passwords can be checked.
	if !a.startHashing(w, r) {
		return
	}
	defer a.doneHashing()
	user, hash, err := a.store.GetLogin(r.Context(), request.ID)
	if err != nil && !errors.Is(err, storepkg.ErrNotFound) {
		accountsUnavailable(w, "read user", err)
		return
	}
	// A known browser that has used up its own tries is like any other.
	count := a.knownBrowser(r, request.ID, hash)
	if count == "" || !a.lock.try(count) {
		count = request.ID
		if !a.lock.try(count) {
			loginLocked(w)
			return
		}
	}
	known := []byte(hash)
	if err != nil {
		known = a.nobody
	}
	if !matches(known, request.Password) || err != nil || user.Disabled {
		failed()
		return
	}
	token := make([]byte, 32)
	_, _ = rand.Read(token) // never fails
	value := base64.RawURLEncoding.EncodeToString(token)
	lasts := sessionLasts
	if request.Remember {
		lasts = rememberedFor
	}
	expires := a.options.Now().Add(lasts)
	if err := a.store.CreateSession(r.Context(), user.ID, hash, hashToken(value), expires); err != nil {
		if errors.Is(err, storepkg.ErrNotFound) {
			failed()
			return
		}
		accountsUnavailable(w, "create session", err)
		return
	}
	a.lock.succeeded(count)
	a.rememberBrowser(w, user.ID, hash)
	cookie := a.cookie(value)
	if request.Remember {
		cookie.Expires = expires // otherwise it goes when the browser closes
	}
	http.SetCookie(w, cookie)
	writeMe(w, user)
}

func (a *accounts) cookie(value string) *http.Cookie {
	return &http.Cookie{Name: sessionCookie, Value: value, Path: "/", HttpOnly: true, Secure: a.options.SecureCookie, SameSite: http.SameSiteLaxMode}
}

func writeMe(w http.ResponseWriter, user domain.User) {
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{
		"id": user.ID, "displayName": user.DisplayName, "role": user.Role, "mustChangePassword": user.MustChangePassword,
	}})
}

func (a *accounts) logout(w http.ResponseWriter, r *http.Request) {
	account, _ := r.Context().Value(accountKey{}).(currentAccount)
	if err := a.store.DeleteSession(r.Context(), account.tokenHash); err != nil {
		accountsUnavailable(w, "delete session", err)
		return
	}
	cookie := a.cookie("")
	cookie.MaxAge = -1
	http.SetCookie(w, cookie)
	w.WriteHeader(http.StatusNoContent)
}

func (a *accounts) me(w http.ResponseWriter, r *http.Request) {
	user, _ := CurrentUser(r.Context())
	writeMe(w, user)
}

func (a *accounts) changePassword(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}
	if !readAccountBody(w, r, &request) {
		return
	}
	account, _ := r.Context().Value(accountKey{}).(currentAccount)
	if err := domain.CheckPassword(request.New); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_PASSWORD", err.Error())
		return
	}
	// Whoever finds a browser left open could guess here as well.
	if !a.startHashing(w, r) {
		return
	}
	defer a.doneHashing()
	if !a.changeLock.try(account.user.ID) {
		loginLocked(w)
		return
	}
	_, current, err := a.store.GetLogin(r.Context(), account.user.ID)
	if err != nil {
		accountsUnavailable(w, "read user", err)
		return
	}
	wrong := func() {
		writeError(w, http.StatusBadRequest, "WRONG_PASSWORD", "the current password is wrong")
	}
	if !matches([]byte(current), request.Current) {
		wrong()
		return
	}
	a.changeLock.succeeded(account.user.ID)
	if request.New == request.Current {
		writeError(w, http.StatusBadRequest, "SAME_PASSWORD", "the new password is the current one")
		return
	}
	hash, err := a.hash(request.New)
	if err == nil {
		err = a.store.ChangePassword(r.Context(), account.user.ID, current, hash, account.tokenHash)
	}
	if errors.Is(err, storepkg.ErrNotFound) {
		wrong() // an admin reset it meanwhile, and that stands
		return
	}
	if err != nil {
		accountsUnavailable(w, "change password", err)
		return
	}
	a.rememberBrowser(w, account.user.ID, hash)
	w.WriteHeader(http.StatusNoContent)
}

func (a *accounts) projects(w http.ResponseWriter, r *http.Request) {
	user, _ := CurrentUser(r.Context())
	var projects []domain.Project
	var err error
	if user.IsAdmin() {
		projects, err = a.store.ListProjects(r.Context())
	} else {
		projects, err = a.store.ListUserProjects(r.Context(), user.ID)
	}
	if err != nil {
		log.Printf("list projects: %v", err)
		writeError(w, http.StatusInternalServerError, "PROJECTS_UNAVAILABLE", "failed to list projects")
		return
	}
	writeData(w, http.StatusOK, projects)
}

// writeData answers with a list as [] when it is empty.
func writeData[T any](w http.ResponseWriter, status int, list []T) {
	if list == nil {
		list = []T{}
	}
	writeJSON(w, status, map[string]any{"data": list})
}

// EnsureFirstAdmin makes the account "admin" with password when there are no users yet, and fails when it cannot:
// nobody could log in. The password has to be changed at the first login, unless keep is set: then it stays and may be
// as short as one likes, for development only.
func EnsureFirstAdmin(ctx context.Context, store AccountStore, password string, keep bool) error {
	has, err := store.HasUsers(ctx)
	if err != nil || has {
		return err
	}
	if password == "" {
		return errors.New("there are no users: set FJORD_BOOTSTRAP_ADMIN_PASSWORD to make the first admin")
	}
	if err := domain.CheckPassword(password); err != nil && !keep {
		return fmt.Errorf("FJORD_BOOTSTRAP_ADMIN_PASSWORD: %w", err)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), passwordCost)
	if err != nil {
		return err
	}
	made, err := store.CreateFirstAdmin(ctx, string(hash), !keep)
	if made {
		log.Print("made the first admin: admin")
		if keep {
			log.Print("warning: its password was not checked and need not be changed (FJORD_BOOTSTRAP_ADMIN_KEEP_PASSWORD)")
		}
	}
	return err
}
