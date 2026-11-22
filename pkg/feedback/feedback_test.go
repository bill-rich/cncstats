package feedback

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
)

const (
	secretClient = "fake-client-secret-aaaa"
	secretLinear = "fake-linear-key-bbbb"
	secretKey    = "fake-session-key-0123456789abcdef-cccc"
)

type env struct {
	t        *testing.T
	router   *gin.Engine
	cfg      Config
	tokens   int
	creates  []map[string]interface{}
	failMake bool
	failList bool
	nextID   int
	issues   map[string]Issue
	mu       sync.Mutex
	userID   string
}

func newEnv(t *testing.T) *env {
	gin.SetMode(gin.TestMode)
	e := &env{t: t, issues: map[string]Issue{}, userID: "1234567890"}
	discord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		switch r.URL.Path {
		case "/oauth2/token":
			e.tokens++
			_ = r.ParseForm()
			if r.PostForm.Get("code") != "good" {
				w.WriteHeader(400)
				return
			}
			io.WriteString(w, `{"access_token":"tok"}`)
		case "/users/@me":
			fmt.Fprintf(w, `{"id":%q,"username":"user","global_name":"<b>Disp</b>"}`, e.userID)
		}
	}))
	linear := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		var body struct {
			Query     string                 `json:"query"`
			Variables map[string]interface{} `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if strings.Contains(body.Query, "issueCreate") {
			if e.failMake {
				io.WriteString(w, `{"errors":[{"message":"boom"}]}`)
				return
			}
			e.creates = append(e.creates, body.Variables)
			e.nextID++
			in := body.Variables["input"].(map[string]interface{})
			is := Issue{ID: fmt.Sprintf("uuid-%d", e.nextID), Identifier: fmt.Sprintf("CNC-%d", e.nextID),
				Title: in["title"].(string), State: IssueState{Name: "Outside", Type: "backlog"}}
			e.issues[is.ID] = is
			b, _ := json.Marshal(map[string]interface{}{"data": map[string]interface{}{"issueCreate": map[string]interface{}{"success": true, "issue": is}}})
			w.Write(b)
			return
		}
		if e.failList {
			io.WriteString(w, `{"errors":[{"message":"boom"}]}`)
			return
		}
		var nodes []Issue
		for _, id := range body.Variables["ids"].([]interface{}) {
			if is, ok := e.issues[id.(string)]; ok {
				is.State.Name = "In Review"
				nodes = append(nodes, is)
			}
		}
		b, _ := json.Marshal(map[string]interface{}{"data": map[string]interface{}{"issues": map[string]interface{}{"nodes": nodes}}})
		w.Write(b)
	}))
	t.Cleanup(discord.Close)
	t.Cleanup(linear.Close)
	e.cfg = Config{
		DiscordClientID: "cid", DiscordClientSecret: secretClient, DiscordRedirectURL: "http://x/feedback/callback",
		SessionKey: secretKey, LinearAPIKey: secretLinear, LinearTeamID: "team-1", LinearStateID: "state-1",
		Dir: filepath.Join(t.TempDir(), "fb"), DiscordAPIBase: discord.URL, DiscordAuthorizeURL: "http://discord.example/authorize",
		LinearAPIURL: linear.URL,
	}
	e.router = gin.New()
	Register(e.router, e.cfg)
	return e
}

func (e *env) do(method, path string, form url.Values, cookies []*http.Cookie) *httptest.ResponseRecorder {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	return w
}

func cookie(w *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == name && c.MaxAge >= 0 {
			return c
		}
	}
	return nil
}

func (e *env) login() *http.Cookie {
	w := e.do("GET", "/feedback/login", nil, nil)
	st := cookie(w, "fb_state")
	w = e.do("GET", "/feedback/callback?code=good&state="+st.Value, nil, []*http.Cookie{st})
	if w.Code != 302 {
		e.t.Fatalf("callback status %d", w.Code)
	}
	s := cookie(w, "fb_session")
	if s == nil {
		e.t.Fatal("no session cookie")
	}
	return s
}

func (e *env) csrf(s *http.Cookie) string {
	var ss session
	if !verifyValue([]byte(e.cfg.SessionKey), s.Value, &ss) {
		e.t.Fatal("bad session")
	}
	return csrfToken([]byte(e.cfg.SessionKey), &ss)
}

func (e *env) post(s *http.Cookie, typ, title, desc string) *httptest.ResponseRecorder {
	return e.do("POST", "/feedback/requests", url.Values{"csrf": {e.csrf(s)}, "type": {typ}, "title": {title}, "description": {desc}}, []*http.Cookie{s})
}

func TestDisabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	RegisterDisabled(r)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/feedback", nil))
	if w.Code != 503 || !strings.Contains(w.Body.String(), "not configured") {
		t.Fatalf("got %d %q", w.Code, w.Body.String())
	}
}

func TestLoginAndCallback(t *testing.T) {
	e := newEnv(t)
	w := e.do("GET", "/feedback/login", nil, nil)
	if w.Code != 302 {
		t.Fatal(w.Code)
	}
	u, _ := url.Parse(w.Header().Get("Location"))
	q := u.Query()
	st := cookie(w, "fb_state")
	if q.Get("scope") != "identify" || q.Get("client_id") != "cid" || q.Get("redirect_uri") != e.cfg.DiscordRedirectURL || q.Get("state") != st.Value {
		t.Fatalf("bad authorize url %s", u)
	}
	// Mismatched and missing state never reach Discord.
	w = e.do("GET", "/feedback/callback?code=good&state=nope", nil, []*http.Cookie{st})
	if w.Code != 302 || w.Header().Get("Location") != "/feedback?error=login" {
		t.Fatal(w.Code, w.Header())
	}
	w = e.do("GET", "/feedback/callback?code=good", nil, nil)
	if w.Header().Get("Location") != "/feedback?error=login" || e.tokens != 0 {
		t.Fatal("state check failed", e.tokens)
	}
	// Tampered and expired state cookies never reach Discord.
	tampered := *st
	tb := []byte(tampered.Value)
	tb[0] ^= 1
	tampered.Value = string(tb)
	expired, _ := newState([]byte(secretKey), time.Now().Add(-2*stateLifetime))
	for _, v := range []string{tampered.Value, expired} {
		c := &http.Cookie{Name: "fb_state", Value: v}
		w = e.do("GET", "/feedback/callback?code=good&state="+v, nil, []*http.Cookie{c})
		if w.Header().Get("Location") != "/feedback?error=login" || e.tokens != 0 {
			t.Fatal("bad state accepted", e.tokens)
		}
	}
	s := e.login()
	if !s.HttpOnly || s.Path != "/feedback" {
		t.Fatal("cookie attributes")
	}
	w = e.do("GET", "/feedback", nil, []*http.Cookie{s})
	body := w.Body.String()
	if !strings.Contains(body, "Signed in as &lt;b&gt;Disp") {
		t.Fatal("expected escaped display name")
	}
	// Tampering signs the user out.
	bad := *s
	for i := 0; i < len(s.Value); i++ {
		b := []byte(s.Value)
		b[i] ^= 1
		bad.Value = string(b)
		w = e.do("GET", "/feedback", nil, []*http.Cookie{&bad})
		if !strings.Contains(w.Body.String(), "Sign in with Discord") {
			t.Fatal("tampered cookie accepted at byte", i)
		}
	}
}

func TestSubmitAndList(t *testing.T) {
	e := newEnv(t)
	s := e.login()
	w := e.post(s, "bug", "  Crash  ", "details")
	if w.Code != 303 || w.Header().Get("Location") != "/feedback?created=CNC-1" {
		t.Fatal(w.Code, w.Header())
	}
	if len(e.creates) != 1 {
		t.Fatal("creates", len(e.creates))
	}
	in := e.creates[0]["input"].(map[string]interface{})
	if in["teamId"] != "team-1" || in["stateId"] != "state-1" || in["title"] != "[Bug] Crash" {
		t.Fatal(in)
	}
	if _, ok := in["labelIds"]; ok {
		t.Fatal("labelIds without config")
	}
	if !strings.Contains(in["description"].(string), "1234567890") {
		t.Fatal("description lacks discord id")
	}
	recs, _ := e.store().List("1234567890")
	if len(recs) != 1 {
		t.Fatal("store")
	}
	w = e.do("GET", "/feedback/requests", nil, []*http.Cookie{s})
	var rows []map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &rows)
	if len(rows) != 1 || rows[0]["status"] != "In Review" || rows[0]["identifier"] != "CNC-1" {
		t.Fatal(w.Body.String())
	}
	// Another user sees nothing.
	e.userID = "999"
	s2 := e.login()
	w = e.do("GET", "/feedback/requests", nil, []*http.Cookie{s2})
	if strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatal(w.Body.String())
	}
	// Linear list failure still renders.
	e.failList = true
	w = e.do("GET", "/feedback", nil, []*http.Cookie{s})
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Unavailable") {
		t.Fatal("expected Unavailable")
	}
}

func TestLabelAndMultibyte(t *testing.T) {
	e := newEnv(t)
	e.cfg.LinearLabelID = "label-1"
	e.router = gin.New()
	Register(e.router, e.cfg)
	s := e.login()
	w := e.post(s, "feature", strings.Repeat("é", 120), strings.Repeat("日", 5000))
	if w.Code != 303 || w.Header().Get("Location") != "/feedback?created=CNC-1" || len(e.creates) != 1 {
		t.Fatal(w.Code, w.Header(), len(e.creates))
	}
	in := e.creates[0]["input"].(map[string]interface{})
	ids, _ := in["labelIds"].([]interface{})
	if len(ids) != 1 || ids[0] != "label-1" {
		t.Fatal(in["labelIds"])
	}
	for _, c := range [][2]string{{strings.Repeat("é", 121), "d"}, {"t", strings.Repeat("日", 5001)}} {
		w = e.post(s, "bug", c[0], c[1])
		if w.Header().Get("Location") != "/feedback?error=invalid" {
			t.Fatal(w.Header())
		}
	}
	if len(e.creates) != 1 {
		t.Fatal("extra linear call")
	}
}

func (e *env) store() *Store { return NewStore(e.cfg.Dir) }

func TestSubmitRejections(t *testing.T) {
	e := newEnv(t)
	if w := e.do("POST", "/feedback/requests", url.Values{"type": {"bug"}}, nil); w.Code != 401 {
		t.Fatal(w.Code)
	}
	s := e.login()
	if w := e.do("POST", "/feedback/requests", url.Values{"type": {"bug"}, "title": {"a"}, "description": {"b"}}, []*http.Cookie{s}); w.Code != 403 {
		t.Fatal(w.Code)
	}
	for _, c := range [][3]string{
		{"other", "t", "d"}, {"bug", "  ", "d"}, {"bug", strings.Repeat("x", 121), "d"}, {"bug", "t", strings.Repeat("y", 5001)},
	} {
		w := e.post(s, c[0], c[1], c[2])
		if w.Code != 303 || w.Header().Get("Location") != "/feedback?error=invalid" {
			t.Fatal(c[0], w.Code, w.Header())
		}
	}
	if len(e.creates) != 0 {
		t.Fatal("linear called")
	}
	e.failMake = true
	w := e.post(s, "feature", "t", "d")
	if w.Header().Get("Location") != "/feedback?error=linear" {
		t.Fatal(w.Header())
	}
	if recs, _ := e.store().List("1234567890"); len(recs) != 0 {
		t.Fatal("stored on failure")
	}
}

func TestRateLimit(t *testing.T) {
	e := newEnv(t)
	s := e.login()
	for i := 0; i < 5; i++ {
		if w := e.post(s, "feature", "t", "d"); w.Code != 303 || !strings.Contains(w.Header().Get("Location"), "created=") {
			t.Fatal(i, w.Header())
		}
	}
	w := e.post(s, "feature", "t", "d")
	if w.Header().Get("Location") != "/feedback?error=rate_limited" || len(e.creates) != 5 {
		t.Fatal(w.Header(), len(e.creates))
	}
}

func TestStoreRejectsBadID(t *testing.T) {
	dir := t.TempDir()
	st := NewStore(filepath.Join(dir, "fb"))
	for _, id := range []string{"../evil", "abc", "", "1/2"} {
		if err := st.Add(id, Record{}); err == nil {
			t.Fatalf("accepted %q", id)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "fb")); err == nil {
		t.Fatal("dir created for rejected id")
	}
}

func TestNoSecretsInLogs(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	e := newEnv(t)
	s := e.login()
	e.post(s, "bug", "t", "d")
	e.failList = true
	rec := e.do("GET", "/feedback", nil, []*http.Cookie{s})
	e.failMake = true
	e.post(s, "bug", "t", "d")
	e.do("GET", "/feedback/callback?code=bad&state=x", nil, nil)
	all := buf.String() + rec.Body.String()
	for _, sec := range []string{secretClient, secretLinear, secretKey} {
		if strings.Contains(all, sec) {
			t.Fatalf("secret leaked: %s", sec)
		}
		for _, c := range e.creates {
			b, _ := json.Marshal(c)
			if strings.Contains(string(b), sec) {
				t.Fatal("secret in linear payload")
			}
		}
	}
}
