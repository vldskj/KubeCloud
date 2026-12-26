package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A change the client gave up on is finished all the same, within a deadline of its own: what it recorded and what
// it made in the cluster would otherwise part. Reads, and an upload's stream, end with the client.
func TestChangesFinishAfterTheClientLeaves(t *testing.T) {
	cases := []struct {
		method, path string
		detached     bool
	}{
		{http.MethodPost, "/api/v1/projects/platform/volumes", true},
		{http.MethodDelete, "/api/v1/projects/platform/snapshots/s", true},
		{http.MethodPatch, "/api/v1/projects/platform/vms/vm", true},
		{http.MethodPut, "/api/v1/projects/platform/load-balancers/lb/listeners", true},
		{http.MethodGet, "/api/v1/projects/platform/vms", false},
		{http.MethodPut, "/api/v1/projects/platform/images/i/upload", false},
		{http.MethodPut, "/api/v1/admin/images/i/upload", false},
	}
	for _, tc := range cases {
		var err error
		var deadline time.Time
		var hasDeadline bool
		handler := finishChanges(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			err = r.Context().Err()
			deadline, hasDeadline = r.Context().Deadline()
		}))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(tc.method, tc.path, nil).WithContext(ctx))
		if tc.detached {
			if err != nil || !hasDeadline || time.Until(deadline) < 29*time.Minute {
				t.Errorf("%s %s: context %v, deadline %v %v", tc.method, tc.path, err, hasDeadline, deadline)
			}
		} else if err == nil {
			t.Errorf("%s %s went on after the client left", tc.method, tc.path)
		}
	}
}
