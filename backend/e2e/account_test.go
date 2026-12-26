//go:build e2e

package e2e

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

// A member uses a project until they are removed from it: then the requests stop, and so does the console that is
// already open. There is no way to delete a user, so the test keeps one of its own, "e2e-member", disabled.
func TestAccounts(t *testing.T) {
	e := newEnv(t)
	const member, project = "e2e-member", "platform"
	password := fmt.Sprintf("e2e-%d", time.Now().UnixNano())

	var made struct {
		Data struct{ TemporaryPassword string }
	}
	status := e.call(t, http.MethodPost, "/admin/users", map[string]any{"id": member, "displayName": "e2e member", "role": "user"}, &made)
	if status == http.StatusConflict {
		e.mustCall(t, http.MethodPatch, "/admin/users/"+member, map[string]any{"disabled": false}, http.StatusOK, nil)
		e.mustCall(t, http.MethodPost, "/admin/users/"+member+"/reset-password", nil, http.StatusOK, &made)
	} else if status != http.StatusCreated {
		t.Fatalf("create user: %d", status)
	}
	membership := "/admin/projects/" + project + "/members/" + member
	t.Cleanup(func() {
		e.tryDelete(membership)
		e.mustCall(t, http.MethodPatch, "/admin/users/"+member, map[string]any{"disabled": true}, http.StatusOK, nil)
	})
	e.mustCall(t, http.MethodPost, "/admin/projects/"+project+"/members", map[string]any{"userIds": []string{member}}, http.StatusNoContent, nil)

	session, err := e.login(member, made.Data.TemporaryPassword)
	if err != nil {
		t.Fatal(err)
	}
	theirs := &env{api: e.api, kube: e.kube, session: session}
	theirs.mustCall(t, http.MethodGet, "/projects", nil, http.StatusForbidden, nil) // the password comes first
	theirs.mustCall(t, http.MethodPut, "/auth/password", map[string]string{"current": made.Data.TemporaryPassword, "new": password}, http.StatusNoContent, nil)
	theirs.mustCall(t, http.MethodGet, "/projects/"+project+"/vms", nil, http.StatusOK, nil)
	theirs.mustCall(t, http.MethodGet, "/projects/data/vms", nil, http.StatusNotFound, nil)
	theirs.mustCall(t, http.MethodGet, "/admin/users", nil, http.StatusForbidden, nil)
	(&env{api: e.api, session: &http.Cookie{Name: "fjord_session", Value: "made-up"}}).
		mustCall(t, http.MethodGet, "/projects", nil, http.StatusUnauthorized, nil)

	vm := e.createVM(t, project, fmt.Sprintf("acc%d", time.Now().Unix()%100000), "")
	e.waitRunning(t, project, vm)
	// Both kinds of console: the serial one and the screen.
	open := map[string]*console{
		"console": theirs.openConsole(t, project, vm),
		"screen":  theirs.openStream(t, "/projects/"+project+"/vms/"+vm+"/vnc"),
	}
	e.mustCall(t, http.MethodDelete, membership, nil, http.StatusNoContent, nil)
	theirs.mustCall(t, http.MethodGet, "/projects/"+project+"/vms", nil, http.StatusNotFound, nil)
	removed, deadline := time.Now(), time.After(90*time.Second)
	for name, c := range open {
	drain:
		for {
			select {
			case _, ok := <-c.out:
				if !ok {
					t.Logf("the %s ended %s after the removal", name, time.Since(removed).Round(time.Second))
					break drain
				}
			case <-deadline:
				t.Fatalf("the %s is still open 90 seconds after the removal", name)
			}
		}
	}
}
