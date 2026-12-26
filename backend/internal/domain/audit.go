package domain

import "time"

// AuditEntry is one thing somebody did or tried. It never holds what they sent.
type AuditEntry struct {
	ID        int64     `json:"id"`
	At        time.Time `json:"at"`
	UserID    string    `json:"userId"` // empty for a login with an ID nobody has
	ProjectID string    `json:"projectId"`
	// ProjectName is the name the project had then. The store fills it in.
	ProjectName string `json:"projectName"`
	Action      string `json:"action"` // method and route, such as DELETE /api/v1/projects/{projectID}/vms/{vmID}
	TargetID    string `json:"targetId"`
	Status      int    `json:"status"` // 0 while it runs, and for good when its end could not be written
	ErrorCode   string `json:"errorCode"`
	Count       int    `json:"count"`
}
