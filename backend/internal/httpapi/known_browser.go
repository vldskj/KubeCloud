package httpapi

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Failed logins are counted per user ID, so anybody can lock a user out by failing on purpose. A browser that has
// logged in as the user before therefore has a count of its own, and is told by a cookie:
// https://owasp.org/www-community/Slow_Down_Online_Guessing_Attacks_with_Device_Cookies
//
// The cookie only picks the count. It lets nobody in without the password.
const (
	browserCookie   = "fjord_browser"
	browserIsKnown  = 180 * 24 * time.Hour
	browserAuthPath = "/api/v1/auth"
)

// signBrowser signs with the hash of the user's password. That is a secret of the server with a random salt in it, so
// no other key is needed, and a new password ends the cookies from before.
func signBrowser(userID, passwordHash, nonce, until string) string {
	mac := hmac.New(sha256.New, []byte(passwordHash))
	mac.Write([]byte("fjord known browser\n" + userID + "\n" + nonce + "\n" + until))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func browserValue(userID, passwordHash, nonce string, until time.Time) string {
	end := strconv.FormatInt(until.Unix(), 10)
	return nonce + "." + end + "." + signBrowser(userID, passwordHash, nonce, end)
}

// rememberBrowser lets the browser be known as one the user has logged in with.
func (a *accounts) rememberBrowser(w http.ResponseWriter, userID, passwordHash string) {
	cookie := a.cookie(browserValue(userID, passwordHash, rand.Text(), a.options.Now().Add(browserIsKnown)))
	cookie.Name, cookie.Path, cookie.MaxAge = browserCookie, browserAuthPath, int(browserIsKnown/time.Second)
	http.SetCookie(w, cookie)
}

// knownBrowser returns what a browser's failed logins are counted under, or "" when the user has not logged in with it
// or has another password since. There may be more than one cookie, as others on the same host can add theirs.
func (a *accounts) knownBrowser(r *http.Request, userID, passwordHash string) string {
	if passwordHash == "" {
		return "" // no such user, and anybody could sign with an empty key
	}
	cookies := r.CookiesNamed(browserCookie)
	for _, cookie := range cookies[:min(len(cookies), 5)] {
		parts := strings.Split(cookie.Value, ".")
		if len(parts) != 3 || !hmac.Equal([]byte(parts[2]), []byte(signBrowser(userID, passwordHash, parts[0], parts[1]))) {
			continue
		}
		if until, err := strconv.ParseInt(parts[1], 10, 64); err == nil && a.options.Now().Unix() < until {
			return "browser " + parts[0] // no user ID has a space
		}
	}
	return ""
}
