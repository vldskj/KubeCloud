package httpapi

import (
	"context"
	"net/http"
	"strings"
	"time"
)

// changeRequestTimeout bounds a change once its client has left: longer than any wait a change makes on the
// cluster, as the Kubernetes worker image's 20 minutes.
const changeRequestTimeout = 30 * time.Minute

// finishChanges runs every change on a context the client's leaving does not cancel. A change records in the
// database and makes in the cluster in turn; cut off between the two, the record and the cluster part, as a VM
// left Provisioning with only its root disk. Reads end with the client, and so does an upload's stream, which is
// only what the client sends.
func finishChanges(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions ||
			strings.HasSuffix(r.URL.Path, "/upload") {
			next.ServeHTTP(w, r)
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), changeRequestTimeout)
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
