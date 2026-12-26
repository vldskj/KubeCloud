package httpapi

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

type AuditStore interface {
	// StartAudit writes what is about to happen, so that it is known also when the API dies on the way.
	StartAudit(ctx context.Context, entry domain.AuditEntry) (int64, error)
	FinishAudit(ctx context.Context, id int64, targetID string, status int, errorCode string) error
	// CountAudit writes something that is over. The same again within a minute only raises the count.
	CountAudit(ctx context.Context, entry domain.AuditEntry) error
}

const (
	auditTimeout = 5 * time.Second
	// auditMaxAnswer is how much of an answer is looked at for its ID or error code.
	auditMaxAnswer = 64 << 10
)

// audited serves a request of somebody logged in and writes it to the audit log when it is a change, lets them in
// somewhere, or is something they may not read. A log that cannot be written does not stop the request.
func (a *accounts) audited(w http.ResponseWriter, r *http.Request, user domain.User, serve http.HandlerFunc) {
	if a.options.Audit == nil {
		serve(w, r)
		return
	}
	entry, ok := a.auditEntry(r)
	if !ok {
		serve(w, r)
		return
	}
	entry.UserID = user.ID
	answer := &auditedWriter{ResponseWriter: w}
	// Without the request's end: the result counts also when the browser is gone.
	ctx := context.WithoutCancel(r.Context())
	if readsOnly(r) && !letsIn(entry.Action) {
		serve(answer, r)
		_, entry.ErrorCode = answer.read()
		if entry.ErrorCode == "ADMIN_REQUIRED" || entry.ErrorCode == "PROJECT_NOT_FOUND" {
			entry.Status = answer.status
			a.countAudit(ctx, entry)
		}
		return
	}

	starting, cancel := context.WithTimeout(ctx, auditTimeout)
	id, err := a.options.Audit.StartAudit(starting, entry)
	cancel()
	if err != nil {
		log.Printf("audit %s by %s: %v", entry.Action, entry.UserID, err)
	}
	serve(answer, r)
	if err != nil {
		return
	}
	made, code := answer.read()
	if entry.TargetID == "" {
		entry.TargetID = made
	} else if answer.status == http.StatusCreated && made != "" {
		entry.TargetID += "/" + made // a subnet in its VPC
	}
	ending, cancel := context.WithTimeout(ctx, auditTimeout)
	defer cancel()
	if err := a.options.Audit.FinishAudit(ending, id, entry.TargetID, answer.statusOrOK(), code); err != nil {
		log.Printf("audit end of %s by %s: %v", entry.Action, entry.UserID, err)
	}
}

// auditLogin serves a login and writes how it went. An ID nobody has is left out: it may be a password typed into the
// wrong field, and made-up ones would fill the log.
func (a *accounts) auditLogin(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
	if a.options.Audit == nil || r.Method != http.MethodPost {
		serve(w, r)
		return
	}
	// One byte more than allowed, so that a body that is too long still is.
	body, _ := io.ReadAll(io.LimitReader(r.Body, accountMaxBody+1))
	r.Body = io.NopCloser(bytes.NewReader(body))
	answer := &auditedWriter{ResponseWriter: w}
	serve(answer, r)

	entry := domain.AuditEntry{Action: "POST /api/v1/auth/login", Status: answer.statusOrOK()}
	_, entry.ErrorCode = answer.read()
	ctx := context.WithoutCancel(r.Context())
	var request struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(body, &request) == nil && domain.CheckUserID(request.ID) == nil {
		reading, cancel := context.WithTimeout(ctx, auditTimeout)
		if user, _, err := a.store.GetLogin(reading, request.ID); err == nil {
			entry.UserID = user.ID
		}
		cancel()
	}
	a.countAudit(ctx, entry)
}

func (a *accounts) countAudit(ctx context.Context, entry domain.AuditEntry) {
	ctx, cancel := context.WithTimeout(ctx, auditTimeout)
	defer cancel()
	if err := a.options.Audit.CountAudit(ctx, entry); err != nil {
		log.Printf("audit %s by %s: %v", entry.Action, entry.UserID, err)
	}
}

// auditEntry says what a request is for, by the route it takes. It is false when there is no such route.
func (a *accounts) auditEntry(r *http.Request) (domain.AuditEntry, bool) {
	for _, handler := range []http.Handler{a.own, a.api} {
		routes, ok := handler.(chi.Routes)
		if !ok {
			continue
		}
		found := chi.NewRouteContext()
		if !routes.Match(found, r.Method, r.URL.Path) {
			continue
		}
		entry := domain.AuditEntry{Action: r.Method + " " + strings.TrimSuffix(found.RoutePattern(), "/")}
		var ids []string
		for i, key := range found.URLParams.Keys {
			switch key {
			case "*":
			case "projectID":
				entry.ProjectID = auditID(found.URLParams.Values[i])
			default:
				ids = append(ids, auditID(found.URLParams.Values[i]))
			}
		}
		entry.TargetID = strings.Join(ids, "/") // the CD-ROM 0 is of a VM
		return entry, true
	}
	return domain.AuditEntry{}, false
}

// letsIn says whether a request that only reads opens a machine or a cluster to who asks. TestEveryChangeIsAudited
// has the list too.
func letsIn(action string) bool {
	for _, end := range []string{"/console/stream", "/vnc", "/kubeconfig"} {
		if strings.HasSuffix(action, end) {
			return true
		}
	}
	return false
}

// auditID is an ID from a path as the database can take it. Anybody logged in can write anything there.
func auditID(id string) string {
	id = strings.ReplaceAll(strings.ToValidUTF8(id, ""), "\x00", "")
	return id[:min(len(id), 200)]
}

func readsOnly(r *http.Request) bool {
	return r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions
}

// auditedWriter remembers the status of an answer, and its start when it may hold an ID or an error code. An answer
// can hold a password too, so only those two are taken out of it.
type auditedWriter struct {
	http.ResponseWriter
	status int
	start  []byte
}

func (w *auditedWriter) WriteHeader(status int) {
	if w.status == 0 && (status >= 200 || status == http.StatusSwitchingProtocols) {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *auditedWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.status >= 400 || w.status == http.StatusCreated || w.status == http.StatusAccepted {
		w.start = append(w.start, b[:min(len(b), auditMaxAnswer-len(w.start))]...)
	}
	return w.ResponseWriter.Write(b)
}

// Hijack is for consoles, whose library asks for it by this name.
func (w *auditedWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, buffer, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.status = http.StatusSwitchingProtocols
	}
	return conn, buffer, err
}

// Unwrap lets http.ResponseController flush.
func (w *auditedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *auditedWriter) statusOrOK() int {
	if w.status == 0 {
		return http.StatusOK // what net/http sends for a handler that wrote nothing
	}
	return w.status
}

func (w *auditedWriter) read() (id, errorCode string) {
	var body struct {
		Data  json.RawMessage
		Error struct{ Code string }
	}
	if json.Unmarshal(w.start, &body) != nil {
		return "", ""
	}
	var made struct {
		ID   string
		User struct{ ID string } // a new user comes with their temporary password
	}
	_ = json.Unmarshal(body.Data, &made) // a list has none
	return cmp.Or(made.ID, made.User.ID), body.Error.Code
}
