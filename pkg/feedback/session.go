package feedback

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	stateCookie     = "fb_state"
	sessionCookie   = "fb_session"
	cookiePath      = "/feedback"
	stateLifetime   = 10 * time.Minute
	sessionLifetime = 7 * 24 * time.Hour
)

type session struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Expires int64  `json:"exp"`
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func mac(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

func signValue(key []byte, v interface{}) (string, error) {
	payload, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	p := base64.RawURLEncoding.EncodeToString(payload)
	return p + "." + base64.RawURLEncoding.EncodeToString(mac(key, p)), nil
}

func verifyValue(key []byte, value string, v interface{}) bool {
	i := strings.IndexByte(value, '.')
	if i < 0 {
		return false
	}
	p := value[:i]
	got, err := base64.RawURLEncoding.DecodeString(value[i+1:])
	if err != nil || !hmac.Equal(got, mac(key, p)) {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(p)
	if err != nil {
		return false
	}
	return json.Unmarshal(raw, v) == nil
}

// csrfToken is the HMAC of "csrf:"+discordID+expiry under the session key.
func csrfToken(key []byte, s *session) string {
	return hex.EncodeToString(mac(key, "csrf:"+s.ID+strconv.FormatInt(s.Expires, 10)))
}

func isSecure(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func setCookie(w http.ResponseWriter, r *http.Request, name, value string, ttl time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     cookiePath,
		MaxAge:   int(ttl / time.Second),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isSecure(r),
	})
}

func clearCookie(w http.ResponseWriter, r *http.Request, name string) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     cookiePath,
		MaxAge:   -1,
		Expires:  time.Unix(0, 0),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isSecure(r),
	})
}

// newState builds a signed OAuth state: random.expiry.mac. The same value is
// sent to Discord and stored in the fb_state cookie.
func newState(key []byte, now time.Time) (string, error) {
	r, err := randomHex(32)
	if err != nil {
		return "", err
	}
	body := r + "." + strconv.FormatInt(now.Add(stateLifetime).Unix(), 10)
	return body + "." + hex.EncodeToString(mac(key, "state:"+body)), nil
}

// stateValid checks the signature and expiry of a state value.
func stateValid(key []byte, v string, now time.Time) bool {
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return false
	}
	body := parts[0] + "." + parts[1]
	got, err := hex.DecodeString(parts[2])
	if err != nil || !hmac.Equal(got, mac(key, "state:"+body)) {
		return false
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	return err == nil && now.Unix() < exp
}
