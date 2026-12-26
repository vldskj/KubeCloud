package httpapi

import (
	"context"
	"net/http"
	"strings"
	"time"
)

// changeRequestTimeout bounds a change, client or not. A change waits on the cluster for well under a minute
// (changeTimeout, subnetUnusedTimeout); the bound only keeps one that hangs from running for ever.
const changeRequestTimeout = 30 * time.Minute

// finishChanges runs every change on a context the client's leaving does not cancel. A change records in the
// database and makes in the cluster in turn; cut off between the two, the record and the cluster part, as a VM
// left Provisioning with only its root disk. Reads end with the client, and so does an upload's stream, which is
// only what the client sends. A change waiting for a lock now waits on after its client has gone, and runs when it
// gets the lock. The account routes are outside this router: each runs in one database transaction, which a cut-off rolls back whole.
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
