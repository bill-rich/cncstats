package feedback

import (
	"context"
	"crypto/hmac"
	_ "embed"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
)

//go:embed templates/page.html
var pageHTML string

var pageTmpl = template.Must(template.New("page").Parse(pageHTML))

const (
	maxBodyBytes   = 64 << 10
	maxTitleRunes  = 120
	maxDescRunes   = 5000
	dailyLimit     = 5
	rateWindow     = 24 * time.Hour
	maxListedItems = 100
)

var identifierPattern = regexp.MustCompile(`^[A-Za-z0-9]{1,10}-[0-9]{1,9}$`)

var errorBanners = map[string]string{
	"invalid":      "Please choose a type and fill in a title (up to 120 characters) and a description (up to 5000 characters).",
	"rate_limited": "You can file up to 5 requests per day. Please try again later.",
	"linear":       "Something went wrong filing your request. Please try again later.",
	"login":        "Discord sign in failed. Please try again.",
}

type handler struct {
	cfg     Config
	key     []byte
	discord *discordClient
	linear  *linearClient
	store   *Store
	locks   sync.Map // discord id -> *sync.Mutex, serializes limit check + create
	now     func() time.Time
}

// Register mounts the feedback routes on router.
func Register(router gin.IRouter, cfg Config) {
	h := &handler{
		cfg:     cfg,
		key:     []byte(cfg.SessionKey),
		discord: newDiscordClient(cfg),
		linear:  newLinearClient(cfg),
		store:   NewStore(cfg.Dir),
		now:     time.Now,
	}
	router.GET("/feedback", h.page)
	router.GET("/feedback/login", h.login)
	router.GET("/feedback/callback", h.callback)
	router.POST("/feedback/logout", h.logout)
	router.POST("/feedback/requests", h.submit)
	router.GET("/feedback/requests", h.listJSON)
}

// RegisterDisabled makes every feedback route answer 503.
func RegisterDisabled(router gin.IRouter) {
	off := func(c *gin.Context) { c.String(http.StatusServiceUnavailable, disabledMessage) }
	router.GET("/feedback", off)
	router.GET("/feedback/login", off)
	router.GET("/feedback/callback", off)
	router.POST("/feedback/logout", off)
	router.POST("/feedback/requests", off)
	router.GET("/feedback/requests", off)
}

func (h *handler) session(r *http.Request) *session {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	var s session
	if !verifyValue(h.key, c.Value, &s) {
		return nil
	}
	if !idPattern.MatchString(s.ID) || h.now().Unix() >= s.Expires {
		return nil
	}
	return &s
}

func (h *handler) csrfOK(s *session, got string) bool {
	return hmac.Equal([]byte(got), []byte(csrfToken(h.key, s)))
}

// requestRow is what players see for one request.
type requestRow struct {
	Identifier string `json:"identifier"`
	Title      string `json:"title"`
	Type       string `json:"type"`
	Status     string `json:"status"`
	CreatedAt  string `json:"created_at"`
}

type pageRow struct {
	requestRow
	TypeLabel string
	Filed     string
}

func typeLabel(t string) string {
	if t == "bug" {
		return "Bug"
	}
	return "Feature"
}

// rows lists the user's requests, newest first, with live status from Linear.
// When Linear fails every status is "Unavailable".
func (h *handler) rows(ctx context.Context, userID string) ([]requestRow, error) {
	recs, err := h.store.List(userID)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(recs, func(i, j int) bool { return recs[i].CreatedAt.After(recs[j].CreatedAt) })
	if len(recs) > maxListedItems {
		recs = recs[:maxListedItems]
	}
	ids := make([]string, 0, len(recs))
	for _, r := range recs {
		ids = append(ids, r.LinearID)
	}
	states := map[string]string{}
	issues, lerr := h.linear.Issues(ctx, ids)
	if lerr != nil {
		log.WithError(lerr).Warn("feedback: linear status lookup failed")
	}
	for _, is := range issues {
		states[is.ID] = is.State.Name
	}
	out := make([]requestRow, 0, len(recs))
	for _, r := range recs {
		st := states[r.LinearID]
		if lerr != nil || st == "" {
			st = "Unavailable"
		}
		out = append(out, requestRow{
			Identifier: r.Identifier,
			Title:      r.Title,
			Type:       r.Type,
			Status:     st,
			CreatedAt:  r.CreatedAt.UTC().Format(time.RFC3339),
		})
	}
	return out, nil
}

func (h *handler) page(c *gin.Context) {
	data := struct {
		SignedIn    bool
		Name        string
		CSRF        string
		Banner      string
		BannerClass string
		Rows        []pageRow
	}{}
	q := c.Request.URL.Query()
	if msg, ok := errorBanners[q.Get("error")]; ok {
		data.Banner, data.BannerClass = msg, "err"
	}
	if s := h.session(c.Request); s != nil {
		data.SignedIn, data.Name, data.CSRF = true, s.Name, csrfToken(h.key, s)
		if id := q.Get("created"); data.Banner == "" && identifierPattern.MatchString(id) {
			data.Banner, data.BannerClass = fmt.Sprintf("Thanks! Your request %s was filed.", id), "ok"
		}
		rows, err := h.rows(c.Request.Context(), s.ID)
		if err != nil {
			log.WithError(err).Warn("feedback: reading request index failed")
		}
		for _, r := range rows {
			filed := r.CreatedAt
			if len(filed) >= 10 {
				filed = filed[:10]
			}
			data.Rows = append(data.Rows, pageRow{requestRow: r, TypeLabel: typeLabel(r.Type), Filed: filed})
		}
	} else if data.Banner != "" && q.Get("error") != "login" {
		// Only the login banner is meaningful when signed out.
		data.Banner = ""
	}
	var buf strings.Builder
	if err := pageTmpl.Execute(&buf, data); err != nil {
		log.WithError(err).Warn("feedback: render failed")
		c.String(http.StatusInternalServerError, "internal error")
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(buf.String()))
}

func (h *handler) login(c *gin.Context) {
	state, err := newState(h.key, h.now())
	if err != nil {
		c.String(http.StatusInternalServerError, "internal error")
		return
	}
	setCookie(c.Writer, c.Request, stateCookie, state, stateLifetime)
	c.Redirect(http.StatusFound, h.discord.AuthorizeURL(state))
}

func (h *handler) loginFailed(c *gin.Context, reason string) {
	log.Warnf("feedback: discord login failed: %s", reason)
	clearCookie(c.Writer, c.Request, stateCookie)
	c.Redirect(http.StatusFound, "/feedback?error=login")
}

func (h *handler) callback(c *gin.Context) {
	qs := c.Query("state")
	ck, err := c.Request.Cookie(stateCookie)
	if qs == "" || err != nil || ck.Value == "" || !hmac.Equal([]byte(qs), []byte(ck.Value)) || !stateValid(h.key, ck.Value, h.now()) {
		h.loginFailed(c, "state missing or mismatched")
		return
	}
	if e := c.Query("error"); e != "" {
		h.loginFailed(c, "discord returned an error")
		return
	}
	code := c.Query("code")
	if code == "" {
		h.loginFailed(c, "no code")
		return
	}
	token, err := h.discord.Exchange(c.Request.Context(), code)
	if err != nil {
		h.loginFailed(c, err.Error())
		return
	}
	u, err := h.discord.Me(c.Request.Context(), token)
	if err != nil {
		h.loginFailed(c, err.Error())
		return
	}
	val, err := signValue(h.key, session{ID: u.ID, Name: u.DisplayName(), Expires: h.now().Add(sessionLifetime).Unix()})
	if err != nil {
		h.loginFailed(c, "could not sign session")
		return
	}
	setCookie(c.Writer, c.Request, sessionCookie, val, sessionLifetime)
	clearCookie(c.Writer, c.Request, stateCookie)
	c.Redirect(http.StatusFound, "/feedback")
}

func (h *handler) logout(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBodyBytes)
	s := h.session(c.Request)
	if s == nil || c.Request.ParseForm() != nil || !h.csrfOK(s, c.Request.PostForm.Get("csrf")) {
		c.String(http.StatusForbidden, "forbidden")
		return
	}
	clearCookie(c.Writer, c.Request, sessionCookie)
	c.Redirect(http.StatusSeeOther, "/feedback")
}

func (h *handler) userLock(id string) *sync.Mutex {
	m, _ := h.locks.LoadOrStore(id, &sync.Mutex{})
	return m.(*sync.Mutex)
}

func buildDescription(name, id, kind, desc string) string {
	return "Submitted via cncstats feedback.\n\n" +
		"- Type: " + typeLabel(kind) + "\n" +
		"- Submitter: " + name + " (Discord ID " + id + ")\n\n" +
		"---\n\n" +
		"## Player submission (untrusted)\n\n" + desc + "\n"
}

func (h *handler) submit(c *gin.Context) {
	s := h.session(c.Request)
	if s == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "sign in required"})
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBodyBytes)
	parseErr := c.Request.ParseForm()
	if !h.csrfOK(s, c.Request.PostForm.Get("csrf")) {
		c.String(http.StatusForbidden, "forbidden")
		return
	}
	redirect := func(code string) { c.Redirect(http.StatusSeeOther, "/feedback?error="+code) }
	kind := c.Request.PostForm.Get("type")
	title := strings.TrimSpace(c.Request.PostForm.Get("title"))
	desc := strings.TrimSpace(c.Request.PostForm.Get("description"))
	tn, dn := utf8.RuneCountInString(title), utf8.RuneCountInString(desc)
	if parseErr != nil || (kind != "bug" && kind != "feature") ||
		tn < 1 || tn > maxTitleRunes || dn < 1 || dn > maxDescRunes {
		redirect("invalid")
		return
	}

	lk := h.userLock(s.ID)
	lk.Lock()
	defer lk.Unlock()
	now := h.now()
	n, err := h.store.CountSince(s.ID, now.Add(-rateWindow))
	if err != nil {
		log.WithError(err).Warn("feedback: reading request index failed")
		redirect("linear")
		return
	}
	if n >= dailyLimit {
		redirect("rate_limited")
		return
	}
	prefix := "[Feature] "
	if kind == "bug" {
		prefix = "[Bug] "
	}
	issue, err := h.linear.CreateIssue(c.Request.Context(), prefix+title, buildDescription(s.Name, s.ID, kind, desc))
	if err != nil {
		log.WithError(err).Warn("feedback: creating linear issue failed")
		redirect("linear")
		return
	}
	if err := h.store.Add(s.ID, Record{
		LinearID: issue.ID, Identifier: issue.Identifier, Title: title, Type: kind, CreatedAt: now.UTC(),
	}); err != nil {
		log.WithError(err).Warn("feedback: saving request record failed")
		redirect("linear")
		return
	}
	c.Redirect(http.StatusSeeOther, "/feedback?created="+url.QueryEscape(issue.Identifier))
}

func (h *handler) listJSON(c *gin.Context) {
	s := h.session(c.Request)
	if s == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "sign in required"})
		return
	}
	rows, err := h.rows(c.Request.Context(), s.ID)
	if err != nil {
		log.WithError(err).Warn("feedback: reading request index failed")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not read requests"})
		return
	}
	if rows == nil {
		rows = []requestRow{}
	}
	c.JSON(http.StatusOK, rows)
}
