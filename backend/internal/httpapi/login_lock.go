package httpapi

import (
	"sync"
	"time"
)

const (
	loginTries  = 10
	loginWindow = 5 * time.Minute
)

// loginLock stops guessing a password. It counts per user ID, and apart from that per browser the user has logged in
// with (known_browser.go). Not per address: behind a load balancer everybody may come from the same one.
type loginLock struct {
	mu  sync.Mutex
	now func() time.Time
	ids map[string]loginAttempts
}

type loginAttempts struct {
	count int
	until time.Time // when the count starts over
}

func newLoginLock(now func() time.Time) *loginLock {
	return &loginLock{now: now, ids: map[string]loginAttempts{}}
}

// try counts an attempt before the password is checked, so that attempts at the same time count too. It is false
// when there were too many.
func (l *loginLock) try(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	for other, a := range l.ids {
		if !now.Before(a.until) {
			delete(l.ids, other)
		}
	}
	a := l.ids[id]
	if a.count >= loginTries {
		return false
	}
	if a.count == 0 || a.count == loginTries-1 {
		a.until = now.Add(loginWindow) // the last one locks for a whole window
	}
	a.count++
	l.ids[id] = a
	return true
}

func (l *loginLock) succeeded(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.ids, id)
}
