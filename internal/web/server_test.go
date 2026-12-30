package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Dukko/ai-usage-tracker/internal/core"
	"github.com/Dukko/ai-usage-tracker/internal/poller"
	"github.com/Dukko/ai-usage-tracker/internal/pricing"
	"github.com/Dukko/ai-usage-tracker/internal/providers"
	"github.com/Dukko/ai-usage-tracker/internal/secrets"
	"github.com/Dukko/ai-usage-tracker/internal/store"
)

type env struct {
	t  *testing.T
	st *store.Store
	s  *Server
	h  http.Handler
}

func newEnv(t *testing.T, cfg Config) *env {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	box, err := secrets.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	s, h, err := newServer(t.Context(), st, box, poller.New(st, box, 10*time.Minute), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &env{t: t, st: st, s: s, h: h}
}

// do sends a request as if from the given IP, with an optional session cookie.
func (e *env) do(method, path, ip, cookie string, form url.Values) *httptest.ResponseRecorder {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	r := httptest.NewRequest(method, path, body)
	r.RemoteAddr = ip + ":1234"
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if cookie != "" {
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	return w
}

func (e *env) login(user, pw, ip string) string {
	e.t.Helper()
	w := e.do("POST", "/login", ip, "", url.Values{"username": {user}, "password": {pw}})
	if w.Code != http.StatusSeeOther {
		e.t.Fatalf("login %s: status %d", user, w.Code)
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookie {
			return c.Value
		}
	}
	e.t.Fatal("no session cookie")
	return ""
}

func (e *env) seed() (sub, api, push int64) {
	e.t.Helper()
	must := func(err error) {
		if err != nil {
			e.t.Helper()
			e.t.Fatal(err)
		}
	}
	var err error
	sub, err = e.st.CreateAccount("Claude Max", "claude-sub", []byte("x"))
	must(err)
	api, err = e.st.CreateAccount("OpenRouter", "openrouter", []byte("x"))
	must(err)
	push, err = e.st.CreateAccount("OpenCode laptop", "opencode", []byte("x"))
	must(err)
	reset := time.Now().Add(2 * time.Hour).Unix()
	must(e.st.SaveResult(sub, &core.Result{Plan: "max", Quotas: []core.Quota{{Window: "5h", UsedPercent: 82, ResetsAt: reset}, {Window: "7d", UsedPercent: 41}}}))
	bal := 61.8
	res := &core.Result{Balance: &bal, Quotas: []core.Quota{{Window: "key limit (monthly)", UsedPercent: 62, Detail: "$62.10 of $100.00",
		ResetsAt: time.Now().AddDate(0, 0, 17).Unix()}}}
	for i := range 30 {
		day := time.Now().UTC().AddDate(0, 0, -i).Format(time.DateOnly)
		res.Costs = append(res.Costs, core.DailyCost{Day: day, USD: 1.5 + float64(i%5)})
		res.Usage = append(res.Usage, core.DailyUsage{Day: day, Model: "anthropic/claude-sonnet", Input: 1000, Output: 300, Requests: 4})
	}
	must(e.st.SaveResult(api, res))
	must(e.st.SaveResult(push, &core.Result{Usage: []core.DailyUsage{{Day: time.Now().UTC().Format(time.DateOnly), Model: "m", Input: 5}}}))
	must(e.st.RecordError(push, "token expired"))
	return
}

var templateErr = regexp.MustCompile(`ZgotmplZ|template error|<no value>`)

func TestPagesRender(t *testing.T) {
	e := newEnv(t, Config{AdminPassword: "correct horse"})
	sub, api, push := e.seed()
	c := e.login("admin", "correct horse", "10.0.0.1")
	for _, path := range []string{"/", "/?show=api&range=90", "/?show=subs&range=7", "/accounts", "/accounts/new", "/settings",
		fmt.Sprintf("/accounts/%d", sub), fmt.Sprintf("/accounts/%d", api), fmt.Sprintf("/accounts/%d?metric=tokens&basis=30", api),
		fmt.Sprintf("/accounts/%d", push)} {
		w := e.do("GET", path, "10.0.0.1", c, nil)
		if w.Code != 200 {
			t.Fatalf("GET %s: %d %s", path, w.Code, w.Body.String())
		}
		if m := templateErr.FindString(w.Body.String()); m != "" {
			t.Errorf("GET %s: found %q in output", path, m)
		}
	}
	body := e.do("GET", fmt.Sprintf("/accounts/%d", api), "10.0.0.1", c, nil).Body.String()
	for _, want := range []string{"Balance runs out", "Burn rate", "Limit reached", "By model"} {
		if !strings.Contains(body, want) {
			t.Errorf("account page missing %q", want)
		}
	}
	subBody := e.do("GET", fmt.Sprintf("/accounts/%d", sub), "10.0.0.1", c, nil).Body.String()
	for _, want := range []string{"Details", "Subscription sign-in (OAuth)"} {
		if !strings.Contains(subBody, want) {
			t.Errorf("subscription account page missing %q", want)
		}
	}
	if !strings.Contains(e.do("GET", "/", "10.0.0.1", c, nil).Body.String(), "At this pace") {
		t.Error("dashboard missing forecast note")
	}
}

func TestAuthRequiredAndHeaders(t *testing.T) {
	e := newEnv(t, Config{AdminPassword: "correct horse"})
	w := e.do("GET", "/settings", "10.0.0.1", "", nil)
	if w.Code != http.StatusSeeOther || !strings.HasPrefix(w.Header().Get("Location"), "/login?next=") {
		t.Fatalf("unauthenticated: %d %s", w.Code, w.Header().Get("Location"))
	}
	if w.Header().Get("X-Frame-Options") != "DENY" || !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Error("missing framing protection")
	}
	if w := e.do("GET", "/api/accounts", "10.0.0.1", "", nil); w.Code != http.StatusUnauthorized {
		t.Errorf("api without auth: %d", w.Code)
	}
	if w := e.do("GET", "/favicon.ico", "10.0.0.1", "", nil); w.Code != 200 || w.Header().Get("Content-Type") != "image/png" {
		t.Errorf("favicon: %d", w.Code)
	}
	if w := e.do("GET", "/static/favicon.svg", "10.0.0.1", "", nil); w.Code != 200 {
		t.Errorf("svg favicon: %d", w.Code)
	}
	if w := e.do("GET", "/login", "10.0.0.1", "", nil); w.Code != 200 {
		t.Errorf("login page: %d", w.Code)
	}
	if w := e.do("GET", "/accounts", "10.0.0.1", "forged", nil); w.Code != http.StatusSeeOther {
		t.Errorf("forged cookie: %d", w.Code)
	}
}

func TestLockout(t *testing.T) {
	e := newEnv(t, Config{AdminPassword: "correct horse"})
	for i := range maxFailures {
		w := e.do("POST", "/login", "10.0.0.9", "", url.Values{"username": {"admin"}, "password": {"nope"}})
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d", i, w.Code)
		}
	}
	w := e.do("POST", "/login", "10.0.0.9", "", url.Values{"username": {"admin"}, "password": {"correct horse"}})
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), "Sign-in paused") {
		t.Fatalf("expected lockout, got %d", w.Code)
	}
	// Another address is unaffected.
	e.login("admin", "correct horse", "10.0.0.10")
}

func TestViewerIsReadOnly(t *testing.T) {
	e := newEnv(t, Config{AdminPassword: "correct horse"})
	_, api, _ := e.seed()
	admin := e.login("admin", "correct horse", "10.0.0.1")
	w := e.do("POST", "/settings/users", "10.0.0.1", admin, url.Values{"username": {"viewer"}, "password": {"viewer-pass"}, "role": {"viewer"}})
	if w.Code != http.StatusSeeOther {
		t.Fatalf("add user: %d %s", w.Code, w.Body.String())
	}
	v := e.login("viewer", "viewer-pass", "10.0.0.2")
	for _, path := range []string{fmt.Sprintf("/accounts/%d/delete", api), fmt.Sprintf("/accounts/%d/poll", api), "/settings/checks", "/settings/tokens", "/accounts/refresh"} {
		if w := e.do("POST", path, "10.0.0.2", v, url.Values{}); w.Code != http.StatusForbidden {
			t.Errorf("viewer POST %s: %d", path, w.Code)
		}
	}
	if w := e.do("GET", "/accounts/new", "10.0.0.2", v, nil); w.Code != http.StatusForbidden {
		t.Errorf("viewer add page: %d", w.Code)
	}
	if w := e.do("GET", "/", "10.0.0.2", v, nil); w.Code != 200 || strings.Contains(w.Body.String(), "Refresh all") {
		t.Errorf("viewer dashboard: %d", w.Code)
	}
	// Viewers can still change their own appearance.
	if w := e.do("POST", "/settings/appearance", "10.0.0.2", v, url.Values{"theme": {"gruvbox"}}); w.Code != http.StatusSeeOther {
		t.Errorf("viewer appearance: %d", w.Code)
	}
	if u, _ := e.st.GetUserByName("viewer"); u.Prefs.Theme != "gruvbox" {
		t.Errorf("theme not saved: %+v", u.Prefs)
	}
}

func TestAPITokenAndLogout(t *testing.T) {
	e := newEnv(t, Config{AdminPassword: "correct horse"})
	e.seed()
	c := e.login("admin", "correct horse", "10.0.0.1")
	w := e.do("POST", "/settings/tokens", "10.0.0.1", c, url.Values{"name": {"Home Assistant"}})
	tok := regexp.MustCompile(`aut_[A-Za-z0-9_-]+`).FindString(w.Body.String())
	if tok == "" {
		t.Fatal("token not shown")
	}
	r := httptest.NewRequest("GET", "/api/accounts", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, r)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"OpenRouter"`) {
		t.Fatalf("api with token: %d %s", rec.Code, rec.Body.String())
	}
	// The read-only token can't reach the HTML UI.
	r = httptest.NewRequest("GET", "/settings", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	e.h.ServeHTTP(rec, r)
	if rec.Code != http.StatusSeeOther {
		t.Errorf("token on HTML page: %d", rec.Code)
	}

	e.do("POST", "/logout", "10.0.0.1", c, url.Values{})
	if w := e.do("GET", "/", "10.0.0.1", c, nil); w.Code != http.StatusSeeOther {
		t.Errorf("session still valid after logout: %d", w.Code)
	}
}

func TestAPIAccountsFields(t *testing.T) {
	e := newEnv(t, Config{AdminPassword: "correct horse"})
	sub, api, push := e.seed()
	c := e.login("admin", "correct horse", "10.0.0.1")
	w := e.do("GET", "/api/accounts", "10.0.0.1", c, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/accounts: %d %s", w.Code, w.Body.String())
	}
	var got []apiAccount
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode /api/accounts: %v", err)
	}
	byID := map[int64]apiAccount{}
	for _, a := range got {
		byID[a.ID] = a
	}

	subAcct, ok := byID[sub]
	if !ok {
		t.Fatalf("missing sub account %d", sub)
	}
	if subAcct.Plan != "max" || len(subAcct.Quotas) != 2 {
		t.Fatalf("sub account = %+v", subAcct)
	}
	qByWin := map[string]float64{}
	for _, q := range subAcct.Quotas {
		qByWin[q.Window] = q.UsedPercent
	}
	if qByWin["5h"] != 82 || qByWin["7d"] != 41 {
		t.Fatalf("sub quotas = %+v", subAcct.Quotas)
	}
	if subAcct.CostToday != nil || subAcct.Cost30d != nil || subAcct.Tokens30d != nil {
		t.Fatalf("sub account should omit spend/token fields: %+v", subAcct)
	}

	apiAcct, ok := byID[api]
	if !ok {
		t.Fatalf("missing api account %d", api)
	}
	if apiAcct.CostToday == nil || *apiAcct.CostToday != 1.5 {
		t.Fatalf("api cost_today_usd = %v, want 1.5", apiAcct.CostToday)
	}
	if apiAcct.Cost30d == nil || *apiAcct.Cost30d != 105.0 {
		t.Fatalf("api cost_30d_usd = %v, want 105.0", apiAcct.Cost30d)
	}
	if apiAcct.Tokens30d == nil || *apiAcct.Tokens30d != 39000 {
		t.Fatalf("api tokens_30d = %v, want 39000", apiAcct.Tokens30d)
	}
	if apiAcct.Balance == nil || *apiAcct.Balance != 61.8 {
		t.Fatalf("api balance_usd = %v, want 61.8", apiAcct.Balance)
	}
	if len(apiAcct.Quotas) != 1 || apiAcct.Quotas[0].Window != "key limit (monthly)" || apiAcct.Quotas[0].UsedPercent != 62 {
		t.Fatalf("api quotas = %+v", apiAcct.Quotas)
	}

	pushAcct, ok := byID[push]
	if !ok {
		t.Fatalf("missing push account %d", push)
	}
	if pushAcct.LastError != "token expired" {
		t.Fatalf("push last_error = %q, want %q", pushAcct.LastError, "token expired")
	}
	if pushAcct.CostToday == nil || *pushAcct.CostToday != 0 || pushAcct.Cost30d == nil || *pushAcct.Cost30d != 0 || pushAcct.Tokens30d == nil || *pushAcct.Tokens30d != 5 {
		t.Fatalf("push totals = today:%v 30d:%v tok:%v", pushAcct.CostToday, pushAcct.Cost30d, pushAcct.Tokens30d)
	}
}

func TestSetupCode(t *testing.T) {
	e := newEnv(t, Config{})
	if w := e.do("GET", "/", "10.0.0.1", "", nil); w.Code != http.StatusSeeOther {
		t.Fatalf("expected redirect, got %d", w.Code)
	}
	if w := e.do("GET", "/login", "10.0.0.1", "", nil); w.Header().Get("Location") != "/setup" {
		t.Fatalf("login should send to setup, got %q", w.Header().Get("Location"))
	}
	form := url.Values{"code": {"WRONG-CODE"}, "username": {"me"}, "password": {"long enough"}, "confirm": {"long enough"}}
	if w := e.do("POST", "/setup", "10.0.0.1", "", form); w.Code != http.StatusBadRequest {
		t.Fatalf("wrong code accepted: %d", w.Code)
	}
	if n, _ := e.st.CountUsers(); n != 0 {
		t.Fatal("user created with wrong code")
	}
}

func TestPasswordHash(t *testing.T) {
	h, err := hashPassword("secret password")
	if err != nil {
		t.Fatal(err)
	}
	if !checkPassword(h, "secret password") || checkPassword(h, "secret passworD") || checkPassword("garbage", "x") {
		t.Fatal("hash check wrong")
	}
}

func TestSafeNext(t *testing.T) {
	for in, want := range map[string]string{"/accounts/3": "/accounts/3", "//evil.com": "/", "https://evil.com": "/", "/\\evil.com": "/", "/login": "/"} {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q", in, got)
		}
	}
}

func TestQuotaForecastFromOneReading(t *testing.T) {
	lvl := func(p float64) string {
		if p >= 90 {
			return "crit"
		}
		return "ok"
	}
	now := time.Now().Unix()
	// 5-hour window, 2 hours in, 40% used: 20%/h, so 100% in 3h is exactly at the reset; 50% used would hit it early.
	one := []store.QuotaSample{{TS: now, UsedPercent: 50, ResetsAt: now + 3*3600}}
	msg, l := quotaForecast("5h", one, now+3*3600, lvl)
	if !strings.Contains(msg, "hits 100%") || l != "crit" {
		t.Errorf("5h at 50%% after 2h: %q %q", msg, l)
	}
	// Weekly window, 1 day in, 5% used: about 35% by the reset.
	one = []store.QuotaSample{{TS: now, UsedPercent: 5, ResetsAt: now + 6*86400}}
	if msg, _ := quotaForecast("7d opus", one, now+6*86400, lvl); !strings.Contains(msg, "about 35%") {
		t.Errorf("weekly: %q", msg)
	}
	// OpenCode Go names: weekly at 49% with 25h left is ~58% by the reset; monthly at 70% with 10 days left hits 100% first.
	one = []store.QuotaSample{{TS: now, UsedPercent: 49}}
	if msg, _ := quotaForecast("weekly", one, now+25*3600, lvl); !strings.Contains(msg, "about 58%") {
		t.Errorf("opencode weekly: %q", msg)
	}
	one = []store.QuotaSample{{TS: now, UsedPercent: 70}}
	if msg, _ := quotaForecast("monthly", one, now+10*86400, lvl); !strings.Contains(msg, "hits 100%") {
		t.Errorf("opencode monthly: %q", msg)
	}
	// Flat history that doesn't reach back to the window start says nothing.
	flat := []store.QuotaSample{{TS: now - 3600, UsedPercent: 70}, {TS: now, UsedPercent: 70}}
	if msg, _ := quotaForecast("budget", flat, now+86400, lvl); msg != "" {
		t.Errorf("flat partial history: %q", msg)
	}
	// Unknown window length with one reading: no guess.
	if msg, _ := quotaForecast("budget: opus", one, now+6*86400, lvl); msg != "" {
		t.Errorf("unknown window: %q", msg)
	}
}

func TestProxyClientIPAndSpoofPrevention(t *testing.T) {
	t.Run("default rightmost XFF ignores CF and X-Real-IP", func(t *testing.T) {
		e := newEnv(t, Config{AdminPassword: "correct horse", TrustProxy: true})
		for i := range maxFailures {
			r := httptest.NewRequest("POST", "/login", strings.NewReader(url.Values{"username": {"admin"}, "password": {"nope"}}.Encode()))
			r.RemoteAddr = "127.0.0.1:4321"
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("CF-Connecting-IP", fmt.Sprintf("9.9.9.%d", i))
			r.Header.Set("X-Real-IP", fmt.Sprintf("8.8.8.%d", i))
			r.Header.Set("X-Forwarded-For", fmt.Sprintf("1.2.3.%d, 198.51.100.7", i))
			w := httptest.NewRecorder()
			e.h.ServeHTTP(w, r)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("attempt %d: got %d", i, w.Code)
			}
		}
		// Still locked out for 198.51.100.7 even with different spoofed left hop and CF header.
		r := httptest.NewRequest("POST", "/login", strings.NewReader(url.Values{"username": {"admin"}, "password": {"correct horse"}}.Encode()))
		r.RemoteAddr = "127.0.0.1:4321"
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("CF-Connecting-IP", "203.0.113.55")
		r.Header.Set("X-Forwarded-For", "1.1.1.1, 198.51.100.7")
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		if w.Code != http.StatusTooManyRequests {
			t.Fatalf("expected lockout for 198.51.100.7, got %d", w.Code)
		}
		// Different rightmost hop is unaffected.
		r2 := httptest.NewRequest("POST", "/login", strings.NewReader(url.Values{"username": {"admin"}, "password": {"correct horse"}}.Encode()))
		r2.RemoteAddr = "127.0.0.1:4321"
		r2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r2.Header.Set("X-Forwarded-For", "198.51.100.7, 198.51.100.8")
		w2 := httptest.NewRecorder()
		e.h.ServeHTTP(w2, r2)
		if w2.Code != http.StatusSeeOther {
			t.Fatalf("different rightmost hop should succeed, got %d", w2.Code)
		}

		// Multi-header X-Forwarded-For picks the rightmost entry of the last header line.
		s := &Server{trustProxy: true}
		rm := httptest.NewRequest("GET", "/", nil)
		rm.RemoteAddr = "127.0.0.1:4321"
		rm.Header.Add("X-Forwarded-For", "10.0.0.1")
		rm.Header.Add("X-Forwarded-For", "10.0.0.2, 198.51.100.9 ")
		if got := s.clientIP(rm); got != "198.51.100.9" {
			t.Fatalf("multi-header XFF: got %q, want %q", got, "198.51.100.9")
		}
	})

	t.Run("configured ProxyHeader CF-Connecting-IP ignores XFF", func(t *testing.T) {
		s := &Server{trustProxy: true, proxyHeader: "CF-Connecting-IP"}
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = "127.0.0.1:4321"
		r.Header.Set("CF-Connecting-IP", " 203.0.113.42 ")
		r.Header.Set("X-Forwarded-For", "1.2.3.4, 198.51.100.7")
		if got := s.clientIP(r); got != "203.0.113.42" {
			t.Fatalf("got %q, want %q", got, "203.0.113.42")
		}
		// Missing configured header falls back to RemoteAddr rather than unconfigured XFF.
		r2 := httptest.NewRequest("GET", "/", nil)
		r2.RemoteAddr = "127.0.0.1:4321"
		r2.Header.Set("X-Forwarded-For", "1.2.3.4, 198.51.100.7")
		if got := s.clientIP(r2); got != "127.0.0.1" {
			t.Fatalf("missing configured header: got %q, want %q", got, "127.0.0.1")
		}
	})

	t.Run("TrustProxy false ignores all proxy headers and X-Forwarded-Proto", func(t *testing.T) {
		s := &Server{trustProxy: false, proxyHeader: "CF-Connecting-IP"}
		r := httptest.NewRequest("GET", "http://tracker.local/", nil)
		r.Host = "tracker.local"
		r.RemoteAddr = "192.0.2.5:9999"
		r.Header.Set("CF-Connecting-IP", "203.0.113.42")
		r.Header.Set("X-Real-IP", "8.8.8.8")
		r.Header.Set("X-Forwarded-For", "1.2.3.4, 198.51.100.7")
		r.Header.Set("X-Forwarded-Proto", "https")
		if got := s.clientIP(r); got != "192.0.2.5" {
			t.Fatalf("clientIP got %q, want %q", got, "192.0.2.5")
		}
		if got := s.baseURL(r); got != "http://tracker.local" {
			t.Fatalf("baseURL got %q, want %q", got, "http://tracker.local")
		}
	})
}

func TestLimiterBoundedMemory(t *testing.T) {
	l := newLimiter()
	for i := range maxLimiterKeys + 500 {
		l.fail(fmt.Sprintf("10.0.%d.%d", i/256, i%256))
	}
	if len(l.failures) > maxLimiterKeys {
		t.Fatalf("limiter grew to %d keys, want <= %d", len(l.failures), maxLimiterKeys)
	}
	// Expired entries are swept before evicting live entries.
	l2 := newLimiter()
	old := time.Now().Add(-lockoutDuration - time.Minute)
	for i := range maxLimiterKeys {
		l2.failures[fmt.Sprintf("k%d", i)] = []time.Time{old}
	}
	l2.failures["live"] = []time.Time{time.Now()}
	l2.fail("new")
	if _, ok := l2.failures["live"]; !ok {
		t.Fatal("live entry evicted before expired entries")
	}
	if len(l2.failures) != 2 {
		t.Fatalf("expected expired entries swept leaving 2 keys, got %d", len(l2.failures))
	}
	// When all entries are live, the key with the oldest latest failure is evicted.
	l3 := newLimiter()
	base := time.Now().Add(-time.Minute)
	for i := range maxLimiterKeys {
		l3.failures[fmt.Sprintf("k%d", i)] = []time.Time{base.Add(time.Duration(i) * time.Millisecond)}
	}
	l3.fail("newest")
	if _, ok := l3.failures["k0"]; ok {
		t.Fatal("oldest key k0 should have been evicted")
	}
	if _, ok := l3.failures["newest"]; !ok {
		t.Fatal("newest key missing")
	}
	if len(l3.failures) != maxLimiterKeys {
		t.Fatalf("len=%d, want %d", len(l3.failures), maxLimiterKeys)
	}
}

func TestHSTSHeader(t *testing.T) {
	t.Run("plain HTTP omits HSTS", func(t *testing.T) {
		e := newEnv(t, Config{AdminPassword: "correct horse", TrustProxy: false})
		r := httptest.NewRequest("GET", "/healthz", nil)
		r.Header.Set("X-Forwarded-Proto", "https")
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		if h := w.Header().Get("Strict-Transport-Security"); h != "" {
			t.Fatalf("unexpected HSTS over plain HTTP: %q", h)
		}
	})

	t.Run("trusted proxy X-Forwarded-Proto https sets HSTS", func(t *testing.T) {
		e := newEnv(t, Config{AdminPassword: "correct horse", TrustProxy: true})
		r := httptest.NewRequest("GET", "/healthz", nil)
		r.Header.Set("X-Forwarded-Proto", "https")
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		if h := w.Header().Get("Strict-Transport-Security"); h != "max-age=31536000; includeSubDomains" {
			t.Fatalf("HSTS = %q", h)
		}
	})

	t.Run("TRACKER_PUBLIC_URL https sets HSTS", func(t *testing.T) {
		t.Setenv("TRACKER_PUBLIC_URL", "https://usage.example.com")
		e := newEnv(t, Config{AdminPassword: "correct horse"})
		w := e.do("GET", "/healthz", "10.0.0.1", "", nil)
		if h := w.Header().Get("Strict-Transport-Security"); h != "max-age=31536000; includeSubDomains" {
			t.Fatalf("HSTS = %q", h)
		}
	})
}

func TestResetMissingUserPassword404(t *testing.T) {
	e := newEnv(t, Config{AdminPassword: "correct horse"})
	admin := e.login("admin", "correct horse", "10.0.0.1")
	w := e.do("POST", "/settings/users/99999/password", "10.0.0.1", admin, url.Values{"password": {"new-valid-pass"}})
	if w.Code != http.StatusNotFound {
		t.Fatalf("reset missing user: got %d, want 404", w.Code)
	}
}

func TestStoreAuthCheckedAndSettingsErrorBanner(t *testing.T) {
	e := newEnv(t, Config{AdminPassword: "correct horse"})
	adminUser, err := e.st.GetUserByName("admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetPassword(99999, "hash"); err != store.ErrNotFound {
		t.Fatalf("SetPassword missing user: got %v, want ErrNotFound", err)
	}
	if err := e.st.DeleteUserChecked(99999); err != store.ErrNotFound {
		t.Fatalf("DeleteUserChecked missing user: got %v, want ErrNotFound", err)
	}
	if err := e.st.DeleteUserChecked(adminUser.ID); err != store.ErrLastAdmin {
		t.Fatalf("DeleteUserChecked last admin: got %v, want ErrLastAdmin", err)
	}
	viewerID, err := e.st.CreateUser("viewer1", "hash", store.RoleViewer)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.DeleteUserChecked(viewerID); err != nil {
		t.Fatalf("DeleteUserChecked viewer: %v", err)
	}
	admin2ID, err := e.st.CreateUser("admin2", "hash", store.RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.DeleteUserChecked(admin2ID); err != nil {
		t.Fatalf("DeleteUserChecked second admin: %v", err)
	}
	if err := e.st.DeleteUserChecked(adminUser.ID); err != store.ErrLastAdmin {
		t.Fatalf("DeleteUserChecked remaining admin: got %v, want ErrLastAdmin", err)
	}

	// Self-delete in HTTP UI returns 400 with top banner linking to #users.
	admin := e.login("admin", "correct horse", "10.0.0.1")
	w := e.do("POST", fmt.Sprintf("/settings/users/%d/delete", adminUser.ID), "10.0.0.1", admin, url.Values{})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("self-delete status: got %d, want 400", w.Code)
	}
	body := w.Body.String()
	if !strings.Contains(body, `href="#users"`) {
		t.Errorf("settings error banner missing anchor link to #users")
	}
	// Missing user delete returns 404.
	if w := e.do("POST", "/settings/users/99999/delete", "10.0.0.1", admin, url.Values{}); w.Code != http.StatusNotFound {
		t.Fatalf("delete missing user: got %d, want 404", w.Code)
	}
}

func TestIngestEndpoint(t *testing.T) {
	e := newEnv(t, Config{AdminPassword: "correct horse"})
	admin := e.login("admin", "correct horse", "10.0.0.1")

	w := e.do("POST", "/accounts/push", "10.0.0.1", admin, url.Values{"provider": {"opencode"}, "name": {"OpenCode push"}})
	if w.Code != http.StatusOK {
		t.Fatalf("create push account: %d %s", w.Code, w.Body.String())
	}
	m := regexp.MustCompile(`<pre class="code">([0-9]+\.[A-Za-z0-9_-]+)</pre>`).FindStringSubmatch(w.Body.String())
	if len(m) != 2 {
		t.Fatalf("push token not found in response: %s", w.Body.String())
	}
	tok := m[1]
	idStr, _, _ := strings.Cut(tok, ".")
	var pushID int64
	fmt.Sscan(idStr, &pushID)

	apiID, err := e.st.CreateAccount("OpenRouter", "openrouter", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}

	post := func(auth, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api/ingest", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, r)
		return rec
	}

	today := time.Now().UTC().Format(time.DateOnly)
	validRow := fmt.Sprintf(`{"rows":[{"day":%q,"model":"claude","input":10,"output":5,"requests":1,"cost_usd":0.1}]}`, today)
	overflow := fmt.Sprintf(`{"rows":[{"day":%q,"model":"a","input":1,"cost_usd":1e308},{"day":%q,"model":"b","input":1,"cost_usd":1e308}]}`, today, today)

	for _, tc := range []struct {
		name, auth, body string
		want             int
	}{
		{"missing token", "", validRow, http.StatusUnauthorized},
		{"malformed token", "Bearer not-a-dot-token", validRow, http.StatusUnauthorized},
		{"wrong secret", "Bearer " + idStr + ".wrongsecret", validRow, http.StatusUnauthorized},
		{"wrong account id", "Bearer 99999.somesecret", validRow, http.StatusUnauthorized},
		{"non-push account id", fmt.Sprintf("Bearer %d.somesecret", apiID), validRow, http.StatusUnauthorized},
		{"malformed JSON", "Bearer " + tok, `{"rows":`, http.StatusBadRequest},
		{"trailing JSON", "Bearer " + tok, `{"rows":[]}{}`, http.StatusBadRequest},
		{"bad day format", "Bearer " + tok, `{"rows":[{"day":"not-a-day","model":"m","input":1}]}`, http.StatusBadRequest},
		{"empty model", "Bearer " + tok, fmt.Sprintf(`{"rows":[{"day":%q,"model":"","input":1}]}`, today), http.StatusBadRequest},
		{"negative input", "Bearer " + tok, fmt.Sprintf(`{"rows":[{"day":%q,"model":"m","input":-1}]}`, today), http.StatusBadRequest},
		{"negative cost", "Bearer " + tok, fmt.Sprintf(`{"rows":[{"day":%q,"model":"m","input":1,"cost_usd":-0.1}]}`, today), http.StatusBadRequest},
		{"overflowing cost sum", "Bearer " + tok, overflow, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := post(tc.auth, tc.body)
			if rec.Code != tc.want {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.want, rec.Body.String())
			}
		})
	}

	// /api/accounts must still serve valid JSON after the rejected overflow payload.
	accRec := e.do("GET", "/api/accounts", "10.0.0.1", admin, nil)
	if accRec.Code != http.StatusOK || !json.Valid(accRec.Body.Bytes()) {
		t.Fatalf("/api/accounts broken after overflow: %d %s", accRec.Code, accRec.Body.String())
	}

	// Duplicate (day, model) rows in one request must aggregate cleanly; whitespace around token allowed.
	dup := fmt.Sprintf(`{"rows":[
		{"day":%q,"model":"m1","input":100,"output":20,"requests":2,"cost_usd":1.0},
		{"day":%q,"model":"m1","input":50,"output":10,"requests":1,"cost_usd":0.5}
	]}`, today, today)
	for i := range 2 {
		rec := post("Bearer  "+tok+" ", dup)
		if rec.Code != http.StatusOK {
			t.Fatalf("valid push #%d: %d %s", i+1, rec.Code, rec.Body.String())
		}
		if got := strings.TrimSpace(rec.Body.String()); got != `{"ok":true,"rows":2}` {
			t.Fatalf("push #%d body = %q", i+1, got)
		}
	}
	days, err := e.st.DailyTotals(pushID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(days) != 1 || days[0].Day != today {
		t.Fatalf("expected 1 day total for %s, got %+v", today, days)
	}
	d := days[0]
	if d.Input != 150 || d.Output != 30 || d.Requests != 3 || d.USD != 1.5 {
		t.Fatalf("aggregated day total = %+v, want input=150 output=30 requests=3 usd=1.5", d)
	}
}

func TestOAuthFinishRejectsDevicePendingAndExpired(t *testing.T) {
	e := newEnv(t, Config{AdminPassword: "correct horse"})
	admin := e.login("admin", "correct horse", "10.0.0.1")

	now := time.Now()
	e.s.addPending(pending{
		PendingAuth: providers.PendingAuth{State: "dev-pending"},
		Provider:    "opencode-console",
		Name:        "OpenCode",
		Created:     now,
		Device:      &providers.DeviceStart{DeviceCode: "dc", UserCode: "UC", VerifyURL: "https://example.com", ExpiresIn: 600, Interval: 5},
	})
	e.s.mu.Lock()
	e.s.pending["expired-oauth"] = pending{
		PendingAuth: providers.PendingAuth{State: "expired-oauth", Verifier: "v"},
		Provider:    "claude-sub",
		Name:        "Claude",
		Created:     now.Add(-31 * time.Minute),
	}
	e.s.pending["non-oauth"] = pending{
		PendingAuth: providers.PendingAuth{State: "non-oauth", Verifier: "v"},
		Provider:    "openrouter",
		Name:        "OpenRouter",
		Created:     now,
	}
	e.s.mu.Unlock()

	for _, tc := range []struct {
		name, pid, wantMsg string
	}{
		{"device pending", "dev-pending", "That login attempt expired"},
		{"expired oauth", "expired-oauth", "That login attempt expired"},
		{"non-oauth provider", "non-oauth", "Unknown subscription provider"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := e.do("POST", "/oauth/finish", "10.0.0.1", admin, url.Values{"pending": {tc.pid}, "code": {"fake"}})
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", w.Code)
			}
			if !strings.Contains(w.Body.String(), tc.wantMsg) {
				t.Fatalf("body missing %q", tc.wantMsg)
			}
		})
	}
}

func TestDefaultThemeIsGruvbox(t *testing.T) {
	if got := themeOrDefault("").ID; got != "gruvbox" {
		t.Fatalf("themeOrDefault(\"\").ID = %q, want gruvbox", got)
	}
	light, dark := systemPair("gruvbox")
	if light.ID != "gruvboxlight" || dark.ID != "gruvbox" {
		t.Fatalf("systemPair(gruvbox) = (%q, %q), want (gruvboxlight, gruvbox)", light.ID, dark.ID)
	}
	light2, dark2 := systemPair("monokai")
	if light2.ID != "gruvboxlight" || dark2.ID != "monokai" {
		t.Fatalf("systemPair(monokai) = (%q, %q), want (gruvboxlight, monokai)", light2.ID, dark2.ID)
	}

	e := newEnv(t, Config{AdminPassword: "correct horse"})
	loginBody := e.do("GET", "/login", "10.0.0.1", "", nil).Body.String()
	for _, want := range []string{`data-theme="gruvbox"`, `data-theme-light="gruvboxlight"`, `data-theme-dark="gruvbox"`} {
		if !strings.Contains(loginBody, want) {
			t.Errorf("/login missing %s", want)
		}
	}
	c := e.login("admin", "correct horse", "10.0.0.1")
	dashBody := e.do("GET", "/", "10.0.0.1", c, nil).Body.String()
	if !strings.Contains(dashBody, `data-theme="gruvbox"`) {
		t.Errorf("/ missing data-theme=\"gruvbox\"")
	}
}

func TestDashboardSpendSharesAndNavAccounts(t *testing.T) {
	e := newEnv(t, Config{AdminPassword: "correct horse"})
	subID, apiID, pushID := e.seed()

	// Add a second API account with smaller spend so shares sort descending.
	api2ID, err := e.st.CreateAccount("Work org", "anthropic-api", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	today := time.Now().UTC().Format(time.DateOnly)
	if err := e.st.SaveResult(api2ID, &core.Result{
		Costs: []core.DailyCost{{Day: today, USD: 21.0}},
		Usage: []core.DailyUsage{{Day: today, Model: "claude", Input: 500}},
	}); err != nil {
		t.Fatal(err)
	}

	nav := e.s.navAccounts(apiID)
	if len(nav) != 4 {
		t.Fatalf("navAccounts len = %d, want 4: %+v", len(nav), nav)
	}
	byID := map[int64]navAccount{}
	for _, item := range nav {
		byID[item.ID] = item
	}
	if byID[subID].Metric != "82%" || byID[subID].Status != "warn" || byID[subID].Current {
		t.Errorf("sub nav = %+v, want 82%% warn Current=false", byID[subID])
	}
	if byID[apiID].Metric != "$105" || !byID[apiID].Current {
		t.Errorf("api nav = %+v, want $105 Current=true", byID[apiID])
	}
	if byID[api2ID].Metric != "$21" || byID[api2ID].Status != "ok" {
		t.Errorf("api2 nav = %+v, want $21 ok", byID[api2ID])
	}
	if byID[pushID].Metric != "Err" || byID[pushID].Status != "crit" {
		t.Errorf("push nav = %+v, want Err crit", byID[pushID])
	}

	shares, todayTotal := computeSpendShares([]accountView{
		{Account: store.Account{ID: api2ID, Name: "Work org"}, AnyCost: true, CostToday: 21.0, CostRange: 21.0},
		{Account: store.Account{ID: apiID, Name: "OpenRouter"}, AnyCost: true, CostToday: 1.5, CostRange: 105.0},
		{Account: store.Account{ID: pushID, Name: "OpenCode"}, AnyCost: false, CostToday: 0, CostRange: 0},
	}, 126.0)
	if todayTotal != 22.5 {
		t.Fatalf("todayTotal = %v, want 22.5", todayTotal)
	}
	if len(shares) != 2 {
		t.Fatalf("shares len = %d, want 2: %+v", len(shares), shares)
	}
	if shares[0].ID != apiID || shares[0].Color != 0 || shares[1].ID != api2ID || shares[1].Color != 1 {
		t.Fatalf("shares order/colors = %+v", shares)
	}
	if sum := shares[0].Percent + shares[1].Percent; sum < 99.9 || sum > 100.1 {
		t.Fatalf("shares percent sum = %v, want ~100", sum)
	}
	emptyShares, zeroToday := computeSpendShares(nil, 0)
	if len(emptyShares) != 0 || zeroToday != 0 {
		t.Fatalf("zero spend shares = %+v, %v", emptyShares, zeroToday)
	}
}

func TestShellHasSidebarAndNoSquircleBadges(t *testing.T) {
	e := newEnv(t, Config{AdminPassword: "correct horse"})
	subID, apiID, pushID := e.seed()

	loginBody := e.do("GET", "/login", "10.0.0.1", "", nil).Body.String()
	for _, forbid := range []string{`<aside class="sidebar">`, "Claude Max", "OpenRouter", "OpenCode laptop", "pbadge"} {
		if strings.Contains(loginBody, forbid) {
			t.Errorf("/login leaked %q", forbid)
		}
	}

	c := e.login("admin", "correct horse", "10.0.0.1")
	dashBody := e.do("GET", "/", "10.0.0.1", c, nil).Body.String()
	for _, want := range []string{
		`<aside class="sidebar">`,
		`<details class="mob-nav">`,
		fmt.Sprintf(`href="/accounts/%d"`, subID),
		fmt.Sprintf(`href="/accounts/%d"`, apiID),
		fmt.Sprintf(`href="/accounts/%d"`, pushID),
		`data-current-url`,
		`Gruvbox Dark`,
	} {
		if !strings.Contains(dashBody, want) {
			t.Errorf("/ missing %q", want)
		}
	}
	if strings.Contains(dashBody, "pbadge") {
		t.Error("/ still contains pbadge")
	}
}

func TestDashboardFlatWorkspaceStructure(t *testing.T) {
	t.Run("empty state", func(t *testing.T) {
		e := newEnv(t, Config{AdminPassword: "correct horse"})
		c := e.login("admin", "correct horse", "10.0.0.1")
		body := e.do("GET", "/", "10.0.0.1", c, nil).Body.String()
		for _, want := range []string{"No accounts yet", "Add your first account", `class="empty-band"`} {
			if !strings.Contains(body, want) {
				t.Errorf("empty / missing %q", want)
			}
		}
	})

	t.Run("all hidden state", func(t *testing.T) {
		e := newEnv(t, Config{AdminPassword: "correct horse"})
		sub, api, push := e.seed()
		u, err := e.st.GetUserByName("admin")
		if err != nil {
			t.Fatal(err)
		}
		if err := e.st.SetPrefs(u.ID, store.Prefs{Hidden: []int64{sub, api, push}}); err != nil {
			t.Fatal(err)
		}
		c := e.login("admin", "correct horse", "10.0.0.1")
		body := e.do("GET", "/", "10.0.0.1", c, nil).Body.String()
		for _, want := range []string{"All accounts are hidden", "Choose accounts to show", `class="empty-band"`} {
			if !strings.Contains(body, want) {
				t.Errorf("hidden / missing %q", want)
			}
		}
	})

	t.Run("seeded flat hairline overview", func(t *testing.T) {
		e := newEnv(t, Config{AdminPassword: "correct horse"})
		e.seed()
		c := e.login("admin", "correct horse", "10.0.0.1")
		body := e.do("GET", "/", "10.0.0.1", c, nil).Body.String()
		for _, want := range []string{
			`<h1>Overview</h1>`,
			`class="tabs"`,
			`class="seg"`,
			`Refresh all`,
			`class="kpi-strip"`,
			`Spend · 30 days`,
			`Tokens · 30 days`,
			`Closest to a limit`,
			`class="share-bar"`,
			`Share of spend · 30 days`,
			`class="sub-row"`,
			`class="win-line"`,
			`class="data-table"`,
			`class="spark spark-api"`,
			`token expired`,
			`At this pace`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("seeded / missing %q", want)
			}
		}
		for _, forbid := range []string{`class="cards"`, `class="card"`, `class="tile"`, `pbadge`} {
			if strings.Contains(body, forbid) {
				t.Errorf("seeded / still contains legacy %q", forbid)
			}
		}
	})
}

func TestAccountDetailFlatBands(t *testing.T) {
	e := newEnv(t, Config{AdminPassword: "correct horse"})
	sub, api, push := e.seed()
	c := e.login("admin", "correct horse", "10.0.0.1")

	apiBody := e.do("GET", fmt.Sprintf("/accounts/%d", api), "10.0.0.1", c, nil).Body.String()
	for _, want := range []string{
		`class="bar"`,
		`class="crumbs"`,
		`class="kpi-strip"`,
		`class="kpi-strip inner-strip"`,
		`class="split-band"`,
		`Rename`,
		`Refresh now`,
		`Delete`,
		`Burn rate`,
		`Projected for`,
		`Limit reached`,
		`Balance runs out`,
		`By model`,
		`Details`,
		`Daily numbers`,
	} {
		if !strings.Contains(apiBody, want) {
			t.Errorf("API detail missing %q", want)
		}
	}
	for _, forbid := range []string{`class="panel"`, `class="tile"`, `pbadge`} {
		if strings.Contains(apiBody, forbid) {
			t.Errorf("API detail still contains legacy %q", forbid)
		}
	}

	subBody := e.do("GET", fmt.Sprintf("/accounts/%d", sub), "10.0.0.1", c, nil).Body.String()
	for _, want := range []string{`class="bar"`, `class="kpi-strip"`, `Limit windows`, `Details`, `Subscription sign-in (OAuth)`} {
		if !strings.Contains(subBody, want) {
			t.Errorf("sub detail missing %q", want)
		}
	}
	for _, forbid := range []string{`class="panel"`, `class="tile"`, `pbadge`} {
		if strings.Contains(subBody, forbid) {
			t.Errorf("sub detail still contains legacy %q", forbid)
		}
	}

	pushBody := e.do("GET", fmt.Sprintf("/accounts/%d", push), "10.0.0.1", c, nil).Body.String()
	for _, want := range []string{`New push token`, `class="err-strip"`, `token expired`} {
		if !strings.Contains(pushBody, want) {
			t.Errorf("push detail missing %q", want)
		}
	}
}

func TestSecondaryPagesFlatRender(t *testing.T) {
	e := newEnv(t, Config{AdminPassword: "correct horse"})
	e.seed()
	c := e.login("admin", "correct horse", "10.0.0.1")

	for _, path := range []string{"/accounts", "/accounts/new", "/settings"} {
		w := e.do("GET", path, "10.0.0.1", c, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", path, w.Code)
		}
		body := w.Body.String()
		if !strings.Contains(body, `class="bar"`) {
			t.Errorf("GET %s missing flat utility bar", path)
		}
		for _, forbid := range []string{`class="panel"`, `pbadge`, `class="auth-card"`} {
			if strings.Contains(body, forbid) {
				t.Errorf("GET %s contains legacy %q", path, forbid)
			}
		}
	}

	settingsBody := e.do("GET", "/settings", "10.0.0.1", c, nil).Body.String()
	for _, anchor := range []string{`href="#appearance"`, `href="#dashboard"`, `href="#checks"`, `href="#users"`, `href="#security"`, `href="#tokens"`} {
		if !strings.Contains(settingsBody, anchor) {
			t.Errorf("/settings missing section tab %s", anchor)
		}
	}
	for _, th := range themes {
		want := fmt.Sprintf(`data-theme="%s"`, th.ID)
		if !strings.Contains(settingsBody, want) {
			t.Errorf("/settings missing theme button %s", want)
		}
	}
	for _, hook := range []string{`id="warn"`, `id="crit"`, `data-out="warn"`, `data-out="crit"`, `data-thresholds`, `th-ok`, `th-crit`} {
		if !strings.Contains(settingsBody, hook) {
			t.Errorf("/settings missing app.js hook %s", hook)
		}
	}

	loginBody := e.do("GET", "/login", "10.0.0.1", "", nil).Body.String()
	if !strings.Contains(loginBody, `class="auth-box"`) || strings.Contains(loginBody, `class="auth-card"`) {
		t.Errorf("/login should use flat auth-box instead of auth-card")
	}

	fresh := newEnv(t, Config{})
	setupBody := fresh.do("GET", "/setup", "10.0.0.1", "", nil).Body.String()
	if !strings.Contains(setupBody, `class="auth-box"`) || !strings.Contains(setupBody, "Create the admin account") {
		t.Errorf("/setup missing flat auth-box or heading")
	}
}

func TestReviewFixesLayoutAndThemeHierarchy(t *testing.T) {
	e := newEnv(t, Config{AdminPassword: "correct horse"})
	e.seed()
	c := e.login("admin", "correct horse", "10.0.0.1")

	css := e.do("GET", "/static/style.css", "10.0.0.1", "", nil).Body.String()
	// 1. Negative-margin .table-wrap must be scoped to padded containers, not unpadded /accounts.
	if strings.Contains(css, ".table-wrap { overflow-x: auto; margin: 0 calc(var(--pad-x) * -1);") {
		t.Error("unscoped negative-margin .table-wrap overflows /accounts horizontally")
	}
	if !strings.Contains(css, ".band .table-wrap, .split-main .table-wrap") {
		t.Error("expected scoped .band .table-wrap, .split-main .table-wrap negative-margin rule")
	}
	// 2. Mobile/tablet Rename popover must align left when .actions wraps.
	if !strings.Contains(css, ".actions .pop.right .pop-body { left: 0; right: auto; }") {
		t.Error("missing narrow-viewport left-align override for .actions .pop.right .pop-body")
	}
	// 3. Long unbroken strings must wrap safely.
	for _, want := range []string{
		".bar-title { font-size: 15px; font-weight: 600; color: var(--text); overflow-wrap: anywhere; }",
		".kpi-sub { font-size: 12.5px; color: var(--muted); margin-top: 5px; overflow-wrap: anywhere; }",
		".share-item a { text-decoration: none; font-weight: 500; color: var(--text); overflow-wrap: anywhere; }",
		".item-row > div { min-width: 0; overflow-wrap: anywhere; }",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("style.css missing wrap guard %q", want)
		}
	}
	// 4. Wrapped .kpi-strip and .add-grid use hairline gap grid (no stray left border on row 2).
	if strings.Contains(css, ".kpi + .kpi { border-left: 1px solid var(--hairline); }") {
		t.Error(".kpi + .kpi border-left leaves stray border when wrapped")
	}
	if strings.Contains(css, ".add-col + .add-col { border-left: 1px solid var(--hairline); }") {
		t.Error(".add-col + .add-col border-left leaves stray border when wrapped")
	}
	// 5. Sidebar active/hover & hairline contrast must work on all 19 themes (including Bg == Surface2 light themes).
	if !strings.Contains(css, "color-mix(in srgb, var(--text) 10%, var(--bg))") {
		t.Error("sidebar active state should mix --text into --bg so light themes with Bg == Surface2 stay distinct")
	}
	if !strings.Contains(css, "--side-line: color-mix(in srgb, var(--text) 12%, var(--bg))") {
		t.Error("missing contrast-safe --side-line token for sidebar hairlines")
	}

	// Ensure /accounts renders cleanly with full-band table inside workspace.
	acctsBody := e.do("GET", "/accounts", "10.0.0.1", c, nil).Body.String()
	if !strings.Contains(acctsBody, `class="data-table full-band"`) {
		t.Error("/accounts missing data-table full-band")
	}
}

func TestEstimatedAPICostUIAndJSON(t *testing.T) {
	e := newEnv(t, Config{AdminPassword: "correct horse"})
	today := time.Now().UTC().Format(time.DateOnly)

	pushID, err := e.st.CreateAccount("OpenCode laptop", "opencode", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SaveResult(pushID, &core.Result{
		Costs: []core.DailyCost{{Day: today, USD: 0}},
		Usage: []core.DailyUsage{
			{Day: today, Model: "claude-sonnet-4-5", Input: 1_000_000, Output: 1_000_000, Requests: 10}, // $3 + $15 = $18.00
		},
	}); err != nil {
		t.Fatal(err)
	}

	apiID, err := e.st.CreateAccount("OpenRouter", "openrouter", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SaveResult(apiID, &core.Result{
		Costs: []core.DailyCost{{Day: today, USD: 5.00}},
		Usage: []core.DailyUsage{
			{Day: today, Model: "gpt-4o", Input: 1_000_000, Requests: 5}, // $2.50
		},
	}); err != nil {
		t.Fatal(err)
	}

	c := e.login("admin", "correct horse", "10.0.0.1")

	// Dashboard: actual Spend stays $5.00 while Est. API cost shows $20.50.
	dash := e.do("GET", "/", "10.0.0.1", c, nil)
	if dash.Code != http.StatusOK {
		t.Fatalf("GET /: %d %s", dash.Code, dash.Body.String())
	}
	dashBody := dash.Body.String()
	if m := templateErr.FindString(dashBody); m != "" {
		t.Fatalf("GET /: template error %q", m)
	}
	for _, want := range []string{"Est. API cost", "$20.50", "$5.00"} {
		if !strings.Contains(dashBody, want) {
			t.Errorf("GET / missing %q", want)
		}
	}
	if strings.Contains(dashBody, "$25.50") {
		t.Error("GET / mixed estimated API cost into billed Spend ($25.50)")
	}

	// Push account page: shows est API cost KPI, metric toggle, and daily est chart.
	pushPage := e.do("GET", fmt.Sprintf("/accounts/%d", pushID), "10.0.0.1", c, nil)
	if pushPage.Code != http.StatusOK {
		t.Fatalf("GET /accounts/%d: %d %s", pushID, pushPage.Code, pushPage.Body.String())
	}
	pushBody := pushPage.Body.String()
	if m := templateErr.FindString(pushBody); m != "" {
		t.Fatalf("GET /accounts/%d: template error %q", pushID, m)
	}
	for _, want := range []string{"Est. API cost", "$18.00", "?metric=est", "?metric=tokens", "Daily est. API cost"} {
		if !strings.Contains(pushBody, want) {
			t.Errorf("GET /accounts/%d missing %q", pushID, want)
		}
	}

	// API account page with ?metric=est: 200 OK, no template errors, By model shows $2.50.
	apiPage := e.do("GET", fmt.Sprintf("/accounts/%d?metric=est", apiID), "10.0.0.1", c, nil)
	if apiPage.Code != http.StatusOK {
		t.Fatalf("GET /accounts/%d?metric=est: %d %s", apiID, apiPage.Code, apiPage.Body.String())
	}
	apiBody := apiPage.Body.String()
	if m := templateErr.FindString(apiBody); m != "" {
		t.Fatalf("GET /accounts/%d?metric=est: template error %q", apiID, m)
	}
	if !strings.Contains(apiBody, "By model") || !strings.Contains(apiBody, "$2.50") {
		t.Errorf("GET /accounts/%d?metric=est missing By model $2.50", apiID)
	}

	// JSON API: billed cost and estimated cost stay separate.
	apiResp := e.do("GET", "/api/accounts", "10.0.0.1", c, nil)
	if apiResp.Code != http.StatusOK {
		t.Fatalf("GET /api/accounts: %d %s", apiResp.Code, apiResp.Body.String())
	}
	var got []apiAccount
	if err := json.Unmarshal(apiResp.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode /api/accounts: %v", err)
	}
	byID := map[int64]apiAccount{}
	for _, a := range got {
		byID[a.ID] = a
	}
	pAcct, ok := byID[pushID]
	if !ok {
		t.Fatalf("missing push account %d", pushID)
	}
	if pAcct.Cost30d == nil || *pAcct.Cost30d != 0 {
		t.Fatalf("push cost_30d_usd = %v, want 0", pAcct.Cost30d)
	}
	if pAcct.EstCost30d == nil || *pAcct.EstCost30d != 18.0 {
		t.Fatalf("push est_cost_30d_usd = %v, want 18.0", pAcct.EstCost30d)
	}
	if pAcct.EstCostToday == nil || *pAcct.EstCostToday != 18.0 {
		t.Fatalf("push est_cost_today_usd = %v, want 18.0", pAcct.EstCostToday)
	}

	aAcct, ok := byID[apiID]
	if !ok {
		t.Fatalf("missing api account %d", apiID)
	}
	if aAcct.Cost30d == nil || *aAcct.Cost30d != 5.0 {
		t.Fatalf("api cost_30d_usd = %v, want 5.0", aAcct.Cost30d)
	}
	if aAcct.EstCost30d == nil || *aAcct.EstCost30d != 2.5 {
		t.Fatalf("api est_cost_30d_usd = %v, want 2.5", aAcct.EstCost30d)
	}
	if aAcct.EstCostToday == nil || *aAcct.EstCostToday != 2.5 {
		t.Fatalf("api est_cost_today_usd = %v, want 2.5", aAcct.EstCostToday)
	}
}

func TestSettingsPricingOverride(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"anthropic": {
				"models": {
					"claude-synced-test": {
						"cost": {"input": 4.0, "output": 20.0, "cache_read": 0.4, "cache_write": 5.0}
					}
				}
			}
		}`)
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	box, err := secrets.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	pr, err := pricing.New(st, pricing.Config{CatalogURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	s, h, err := newServer(t.Context(), st, box, poller.New(st, box, 10*time.Minute), Config{
		AdminPassword: "correct horse",
		Pricing:       pr,
	})
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, st: st, s: s, h: h}
	e.seed()
	admin := e.login("admin", "correct horse", "10.0.0.1")

	// Admin sees #pricing section and observed model from seeded usage.
	getW := e.do("GET", "/settings", "10.0.0.1", admin, nil)
	if getW.Code != http.StatusOK {
		t.Fatalf("GET /settings: %d %s", getW.Code, getW.Body.String())
	}
	body := getW.Body.String()
	if m := templateErr.FindString(body); m != "" {
		t.Fatalf("GET /settings: template error %q", m)
	}
	for _, want := range []string{`href="#pricing"`, `id="pricing"`, `action="/settings/pricing/override"`, `action="/settings/pricing/refresh"`, "anthropic/claude-sonnet", `<datalist id="observed-models">`, "per 1M tokens (USD)"} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /settings missing %q", want)
		}
	}

	// Save override with blank cache_read (nil -> fallback) and explicit 0 cache_write.
	saveW := e.do("POST", "/settings/pricing/override", "10.0.0.1", admin, url.Values{
		"model":       {"custom/model"},
		"input":       {"2.5"},
		"output":      {"10"},
		"cache_read":  {""},
		"cache_write": {"0"},
	})
	if saveW.Code != http.StatusSeeOther || saveW.Header().Get("Location") != "/settings?ok=pricing-saved#pricing" {
		t.Fatalf("save override: %d location=%q body=%s", saveW.Code, saveW.Header().Get("Location"), saveW.Body.String())
	}

	overrides, err := e.st.ListModelPrices(core.PriceSourceOverride)
	if err != nil {
		t.Fatal(err)
	}
	if len(overrides) != 1 {
		t.Fatalf("overrides len = %d, want 1: %+v", len(overrides), overrides)
	}
	ov := overrides[0]
	if ov.Model != "custom/model" || ov.Input != 2.5 || ov.Output != 10 {
		t.Fatalf("override = %+v, want model=custom/model input=2.5 output=10", ov)
	}
	if ov.CacheRead != nil {
		t.Fatalf("override CacheRead = %v, want nil", *ov.CacheRead)
	}
	if ov.CacheWrite == nil || *ov.CacheWrite != 0 {
		t.Fatalf("override CacheWrite = %v, want &0.0", ov.CacheWrite)
	}

	got, ok := e.s.pr.Resolver().Lookup("custom/model")
	if !ok || got.Source != core.PriceSourceOverride || got.Input != 2.5 || got.Output != 10 || got.CacheRead != nil || got.CacheWrite == nil || *got.CacheWrite != 0 {
		t.Fatalf("resolver lookup custom/model = (%+v, %v)", got, ok)
	}

	// Render settings with saved override and confirm flash + remove button.
	afterSave := e.do("GET", "/settings?ok=pricing-saved", "10.0.0.1", admin, nil)
	if afterSave.Code != http.StatusOK {
		t.Fatalf("GET /settings?ok=pricing-saved: %d", afterSave.Code)
	}
	afterSaveBody := afterSave.Body.String()
	for _, want := range []string{"Model price saved.", `action="/settings/pricing/delete"`, "custom/model", "data-confirm"} {
		if !strings.Contains(afterSaveBody, want) {
			t.Errorf("GET /settings after save missing %q", want)
		}
	}

	// Delete override removes it from SQLite and resolver.
	delW := e.do("POST", "/settings/pricing/delete", "10.0.0.1", admin, url.Values{"model": {"custom/model"}})
	if delW.Code != http.StatusSeeOther || delW.Header().Get("Location") != "/settings?ok=pricing-deleted#pricing" {
		t.Fatalf("delete override: %d location=%q", delW.Code, delW.Header().Get("Location"))
	}
	overrides, err = e.st.ListModelPrices(core.PriceSourceOverride)
	if err != nil {
		t.Fatal(err)
	}
	if len(overrides) != 0 {
		t.Fatalf("overrides after delete = %+v, want empty", overrides)
	}
	if _, ok := e.s.pr.Resolver().Lookup("custom/model"); ok {
		t.Fatal("custom/model still resolves after delete")
	}

	// Deleting a missing override returns 404.
	if w := e.do("POST", "/settings/pricing/delete", "10.0.0.1", admin, url.Values{"model": {"does/not-exist"}}); w.Code != http.StatusNotFound {
		t.Fatalf("delete missing override: got %d, want 404", w.Code)
	}

	// Refresh catalog pulls from mocked httptest.NewServer and updates resolver.
	if e.s.pr.CatalogCount() != 0 {
		t.Fatalf("initial catalog count = %d, want 0", e.s.pr.CatalogCount())
	}
	refW := e.do("POST", "/settings/pricing/refresh", "10.0.0.1", admin, url.Values{})
	if refW.Code != http.StatusSeeOther || refW.Header().Get("Location") != "/settings?ok=pricing-refreshed#pricing" {
		t.Fatalf("refresh catalog: %d location=%q body=%s", refW.Code, refW.Header().Get("Location"), refW.Body.String())
	}
	if e.s.pr.CatalogCount() == 0 {
		t.Fatal("catalog count stayed 0 after refresh")
	}
	synced, ok := e.s.pr.Resolver().Lookup("claude-synced-test")
	if !ok || synced.Source != core.PriceSourceCatalog || synced.Input != 4.0 || synced.Output != 20.0 {
		t.Fatalf("synced lookup = (%+v, %v)", synced, ok)
	}
}

func TestSettingsPricingAuthAndValidation(t *testing.T) {
	e := newEnv(t, Config{AdminPassword: "correct horse"})
	e.seed()
	admin := e.login("admin", "correct horse", "10.0.0.1")

	w := e.do("POST", "/settings/users", "10.0.0.1", admin, url.Values{"username": {"viewer"}, "password": {"viewer-pass"}, "role": {"viewer"}})
	if w.Code != http.StatusSeeOther {
		t.Fatalf("add viewer: %d %s", w.Code, w.Body.String())
	}
	viewer := e.login("viewer", "viewer-pass", "10.0.0.2")

	for _, path := range []string{"/settings/pricing/override", "/settings/pricing/delete", "/settings/pricing/refresh"} {
		if vw := e.do("POST", path, "10.0.0.2", viewer, url.Values{"model": {"x"}, "input": {"1"}, "output": {"2"}}); vw.Code != http.StatusForbidden {
			t.Errorf("viewer POST %s: got %d, want 403", path, vw.Code)
		}
	}
	viewerSettings := e.do("GET", "/settings", "10.0.0.2", viewer, nil)
	if viewerSettings.Code != http.StatusOK {
		t.Fatalf("viewer GET /settings: %d", viewerSettings.Code)
	}
	viewerBody := viewerSettings.Body.String()
	if strings.Contains(viewerBody, `action="/settings/pricing/override"`) {
		t.Error("viewer GET /settings exposed pricing override form")
	}
	if strings.Contains(viewerBody, `href="#pricing"`) {
		t.Error("viewer GET /settings exposed pricing nav link")
	}

	// Admin refresh when catalog sync is disabled (Config{Pricing: nil}) returns 400 anchored at pricing.
	disW := e.do("POST", "/settings/pricing/refresh", "10.0.0.1", admin, url.Values{})
	if disW.Code != http.StatusBadRequest || !strings.Contains(disW.Body.String(), `href="#pricing"`) || !strings.Contains(disW.Body.String(), "Live catalog sync is disabled.") {
		t.Errorf("disabled refresh: status=%d, expected 400 anchored at #pricing", disW.Code)
	}

	// Validation cases: all must return 400 anchored at #pricing and store zero rows.
	tooLong := strings.Repeat("a", 301)
	for _, tc := range []struct {
		name string
		form url.Values
	}{
		{"empty model", url.Values{"model": {"   "}, "input": {"1"}, "output": {"2"}}},
		{"model too long", url.Values{"model": {tooLong}, "input": {"1"}, "output": {"2"}}},
		{"negative input", url.Values{"model": {"m/a"}, "input": {"-1"}, "output": {"2"}}},
		{"negative output", url.Values{"model": {"m/a"}, "input": {"1"}, "output": {"-0.5"}}},
		{"NaN input", url.Values{"model": {"m/a"}, "input": {"NaN"}, "output": {"2"}}},
		{"Inf input", url.Values{"model": {"m/a"}, "input": {"Inf"}, "output": {"2"}}},
		{"NaN output", url.Values{"model": {"m/a"}, "input": {"1"}, "output": {"NaN"}}},
		{"Inf cache_read", url.Values{"model": {"m/a"}, "input": {"1"}, "output": {"2"}, "cache_read": {"Inf"}}},
		{"non-numeric cache_read", url.Values{"model": {"m/a"}, "input": {"1"}, "output": {"2"}, "cache_read": {"abc"}}},
		{"negative cache_write", url.Values{"model": {"m/a"}, "input": {"1"}, "output": {"2"}, "cache_write": {"-1"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := e.do("POST", "/settings/pricing/override", "10.0.0.1", admin, tc.form)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", rec.Code)
			}
			if !strings.Contains(rec.Body.String(), `href="#pricing"`) {
				t.Errorf("missing error anchor href=\"#pricing\"")
			}
		})
	}

	rows, err := e.st.ListModelPrices(core.PriceSourceOverride)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("expected 0 override rows after invalid submissions, got %+v", rows)
	}
}
