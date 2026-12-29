package providers

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dukko/ai-usage-tracker/internal/core"
)

func TestParsePasted(t *testing.T) {
	cases := []struct{ in, code, state string }{
		{"abc", "abc", ""},
		{"  abc#xyz \n", "abc", "xyz"},
		{"http://localhost:1455/auth/callback?code=c1&scope=openid&state=s1", "c1", "s1"},
	}
	for _, c := range cases {
		code, state := parsePasted(c.in)
		if code != c.code || state != c.state {
			t.Errorf("parsePasted(%q) = %q,%q want %q,%q", c.in, code, state, c.code, c.state)
		}
	}
}

func TestCheckPastedState(t *testing.T) {
	p := PendingAuth{State: "good"}
	if _, err := checkPasted("code#bad", p); err == nil {
		t.Error("expected state mismatch")
	}
	if code, err := checkPasted("code#good", p); err != nil || code != "code" {
		t.Errorf("got %q, %v", code, err)
	}
}

func TestWindowNames(t *testing.T) {
	if got := windowName(18000); got != "5h" {
		t.Errorf("windowName(18000) = %q", got)
	}
	if got := windowName(604800); got != "7d" {
		t.Errorf("windowName(604800) = %q", got)
	}
	if got := claudeWindowName("seven_day_opus"); got != "7d opus" {
		t.Errorf("claudeWindowName = %q", got)
	}
}

func TestChatGPTImport(t *testing.T) {
	payload := base64.RawURLEncoding.EncodeToString([]byte(
		`{"exp":2000000000,"https://api.openai.com/auth":{"chatgpt_account_id":"acct_1","chatgpt_plan_type":"pro"}}`))
	jwt := "h." + payload + ".s"
	c, err := chatgptSub{}.ImportJSON([]byte(`{"tokens":{"id_token":"` + jwt + `","access_token":"` + jwt + `","refresh_token":"r"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.AccountID != "acct_1" || c.Plan != "pro" || c.ExpiresAt != 2000000000 || c.RefreshToken != "r" {
		t.Errorf("unexpected creds: %+v", c)
	}
}

func TestClaudeImport(t *testing.T) {
	c, err := claudeSub{}.ImportJSON([]byte(`{"claudeAiOauth":{"accessToken":"a","refreshToken":"r","expiresAt":1700000000000,"subscriptionType":"max"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessToken != "a" || c.ExpiresAt != 1700000000 || c.Plan != "max" {
		t.Errorf("unexpected creds: %+v", c)
	}
}

func TestAnthropicAPIFetch(t *testing.T) {
	var usageCalls, costCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "sk-ant-admin-test" || r.Header.Get("anthropic-version") != "2023-06-01" {
			http.Error(w, "bad headers", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/organizations/usage_report/messages":
			n := usageCalls.Add(1)
			switch r.URL.Query().Get("page") {
			case "":
				w.Write([]byte(`{
					"data":[{"starting_at":"2026-11-10T00:00:00Z","results":[
						{"model":"claude-sonnet","uncached_input_tokens":100,"cache_read_input_tokens":20,"output_tokens":30,
						 "cache_creation":{"ephemeral_1h_input_tokens":11,"ephemeral_5m_input_tokens":22}}
					]}],
					"has_more":true,"next_page":"p2"
				}`))
			case "p2":
				if n > 2 {
					t.Errorf("usage pagination did not stop on repeated next_page (calls=%d)", n)
					w.Write([]byte(`{"data":[],"has_more":false}`))
					return
				}
				// Repeat cursor "p2" to exercise the repeating-cursor guard.
				w.Write([]byte(`{
					"data":[{"starting_at":"2026-11-10T00:00:00Z","results":[
						{"model":"claude-sonnet","uncached_input_tokens":50,"cache_read_input_tokens":5,"output_tokens":10,
						 "cache_creation":{"ephemeral_1h_input_tokens":3,"ephemeral_5m_input_tokens":4}}
					]}],
					"has_more":true,"next_page":"p2"
				}`))
			}
		case "/v1/organizations/cost_report":
			n := costCalls.Add(1)
			if r.URL.Query().Get("page") == "" {
				w.Write([]byte(`{
					"data":[{"starting_at":"2026-11-10T00:00:00Z","results":[{"amount":"125.5","currency":"USD"}]}],
					"has_more":true,"next_page":"c2"
				}`))
				return
			}
			if n > 2 {
				t.Errorf("cost pagination did not stop on repeated next_page (calls=%d)", n)
				w.Write([]byte(`{"data":[],"has_more":false}`))
				return
			}
			w.Write([]byte(`{
				"data":[{"starting_at":"2026-11-10T00:00:00Z","results":[{"amount":"24.5","currency":"USD"}]}],
				"has_more":true,"next_page":"c2"
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	old := anthropicBase
	anthropicBase = srv.URL
	t.Cleanup(func() { anthropicBase = old })

	res, err := anthropicAPI{}.Fetch(context.Background(), &core.Credentials{APIKey: "sk-ant-admin-test"})
	if err != nil {
		t.Fatal(err)
	}
	if usageCalls.Load() != 2 || costCalls.Load() != 2 {
		t.Fatalf("calls usage=%d cost=%d, want 2,2", usageCalls.Load(), costCalls.Load())
	}
	if len(res.Usage) != 1 {
		t.Fatalf("usage = %+v", res.Usage)
	}
	u := res.Usage[0]
	if u.Day != "2026-11-10" || u.Model != "claude-sonnet" || u.Input != 150 || u.Output != 40 || u.CacheRead != 25 || u.CacheWrite != 40 {
		t.Fatalf("unexpected usage: %+v", u)
	}
	if len(res.Costs) != 1 || res.Costs[0].Day != "2026-11-10" || res.Costs[0].USD != 1.5 {
		t.Fatalf("unexpected costs: %+v", res.Costs)
	}
}

func TestOpenAIAPIFetch(t *testing.T) {
	var usageCalls, costCalls atomic.Int32
	dayTS := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC).Unix()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-admin-test" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/organization/usage/completions":
			n := usageCalls.Add(1)
			if r.URL.Query().Get("page") == "" {
				w.Write([]byte(`{
					"data":[{"start_time":1794268800,"results":[
						{"model":"gpt-5","input_tokens":50,"input_cached_tokens":80,"output_tokens":10,"num_model_requests":2}
					]}],
					"has_more":true,"next_page":"u2"
				}`))
				return
			}
			if n > 2 {
				t.Errorf("usage pagination did not stop on repeated next_page (calls=%d)", n)
				w.Write([]byte(`{"data":[],"has_more":false}`))
				return
			}
			w.Write([]byte(`{
				"data":[{"start_time":1794268800,"results":[
					{"model":"gpt-5","input_tokens":100,"input_cached_tokens":25,"output_tokens":20,"num_model_requests":3}
				]}],
				"has_more":true,"next_page":"u2"
			}`))
		case "/v1/organization/costs":
			n := costCalls.Add(1)
			if r.URL.Query().Get("page") == "" {
				w.Write([]byte(`{
					"data":[{"start_time":1794268800,"results":[{"amount":{"value":1.25,"currency":"usd"}}]}],
					"has_more":true,"next_page":"c2"
				}`))
				return
			}
			if n > 2 {
				t.Errorf("cost pagination did not stop on repeated next_page (calls=%d)", n)
				w.Write([]byte(`{"data":[],"has_more":false}`))
				return
			}
			w.Write([]byte(`{
				"data":[{"start_time":1794268800,"results":[{"amount":{"value":0.75,"currency":"usd"}}]}],
				"has_more":true,"next_page":"c2"
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	old := openaiBase
	openaiBase = srv.URL
	t.Cleanup(func() { openaiBase = old })

	res, err := openaiAPI{}.Fetch(context.Background(), &core.Credentials{APIKey: "sk-admin-test"})
	if err != nil {
		t.Fatal(err)
	}
	if usageCalls.Load() != 2 || costCalls.Load() != 2 {
		t.Fatalf("calls usage=%d cost=%d, want 2,2", usageCalls.Load(), costCalls.Load())
	}
	wantDay := dayOf(time.Unix(dayTS, 0))
	if len(res.Usage) != 1 {
		t.Fatalf("usage = %+v", res.Usage)
	}
	u := res.Usage[0]
	// Row 1 clamps max(0, 50-80)=0; row 2 adds 100-25=75.
	if u.Day != wantDay || u.Model != "gpt-5" || u.Input != 75 || u.CacheRead != 105 || u.Output != 30 || u.Requests != 5 {
		t.Fatalf("unexpected usage: %+v", u)
	}
	if len(res.Costs) != 1 || res.Costs[0].Day != wantDay || res.Costs[0].USD != 2.0 {
		t.Fatalf("unexpected costs: %+v", res.Costs)
	}
}

func TestClaudeSubFetchAndNoRefreshOn403(t *testing.T) {
	var usageStatus atomic.Int32
	var refreshes atomic.Int32
	var profileCalls atomic.Int32
	usageStatus.Store(http.StatusOK)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			refreshes.Add(1)
			w.Write([]byte(`{"access_token":"acc-new","refresh_token":"ref-new","expires_in":3600}`))
		case "/usage":
			if st := int(usageStatus.Load()); st != http.StatusOK {
				if st == http.StatusUnauthorized && r.Header.Get("Authorization") == "Bearer acc-new" {
					// refreshed retry succeeds
				} else {
					w.WriteHeader(st)
					w.Write([]byte(`{"error":"denied"}`))
					return
				}
			}
			w.Write([]byte(`{
				"five_hour":{"utilization":42.5,"resets_at":"2030-01-02T03:04:05Z"},
				"seven_day":{"utilization":15.0,"resets_at":null}
			}`))
		case "/profile":
			profileCalls.Add(1)
			w.Write([]byte(`{"account":{"has_claude_max":true,"has_claude_pro":false},"organization":{"organization_type":"claude_max"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	oldTok, oldUsage, oldProf := claudeTokenURL, claudeUsageURL, claudeProfileURL
	claudeTokenURL = srv.URL + "/token"
	claudeUsageURL = srv.URL + "/usage"
	claudeProfileURL = srv.URL + "/profile"
	t.Cleanup(func() {
		claudeTokenURL, claudeUsageURL, claudeProfileURL = oldTok, oldUsage, oldProf
	})

	// 1. 403 must NOT trigger token refresh or rotate refresh token.
	usageStatus.Store(http.StatusForbidden)
	c := &core.Credentials{
		AccessToken:  "acc-old",
		RefreshToken: "ref-old",
		ExpiresAt:    time.Now().Add(time.Hour).Unix(),
		Plan:         "pro",
	}
	_, err := claudeSub{}.Fetch(context.Background(), c)
	var he *HTTPError
	if !errors.As(err, &he) || he.Status != http.StatusForbidden {
		t.Fatalf("403 fetch err = %v, want HTTP 403", err)
	}
	if refreshes.Load() != 0 || c.RefreshToken != "ref-old" || c.Plan != "pro" {
		t.Fatalf("403 should not refresh: refreshes=%d creds=%+v", refreshes.Load(), c)
	}

	// 2. 401 refreshes token, clears cached Plan, and re-reads /profile.
	usageStatus.Store(http.StatusUnauthorized)
	res, err := claudeSub{}.Fetch(context.Background(), c)
	if err != nil {
		t.Fatalf("401 refresh fetch failed: %v", err)
	}
	if refreshes.Load() != 1 || profileCalls.Load() != 1 {
		t.Fatalf("refreshes=%d profileCalls=%d, want 1,1", refreshes.Load(), profileCalls.Load())
	}
	if c.AccessToken != "acc-new" || c.RefreshToken != "ref-new" || c.Plan != "max" || res.Plan != "max" {
		t.Fatalf("expected refreshed creds and updated plan, creds=%+v res.Plan=%q", c, res.Plan)
	}
	got := map[string]core.Quota{}
	for _, q := range res.Quotas {
		got[q.Window] = q
	}
	if q := got["5h"]; q.UsedPercent != 42.5 || q.ResetsAt == 0 {
		t.Fatalf("5h quota = %+v", q)
	}
	if q := got["7d"]; q.UsedPercent != 15.0 || q.ResetsAt != 0 {
		t.Fatalf("7d quota = %+v", q)
	}
}

func TestChatGPTSubFetch(t *testing.T) {
	var usageStatus atomic.Int32
	var refreshes atomic.Int32
	usageStatus.Store(http.StatusOK)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			refreshes.Add(1)
			w.Write([]byte(`{"access_token":"cg-new","refresh_token":"cg-ref-new","expires_in":3600}`))
		case "/usage":
			if st := int(usageStatus.Load()); st != http.StatusOK {
				if st == http.StatusUnauthorized && r.Header.Get("Authorization") == "Bearer cg-new" {
					// refreshed retry succeeds
				} else {
					w.WriteHeader(st)
					w.Write([]byte(`{"error":"denied"}`))
					return
				}
			}
			w.Write([]byte(`{
				"plan_type":"plus",
				"rate_limit":{
					"primary_window":{"used_percent":30,"limit_window_seconds":18000,"reset_after_seconds":600,"reset_at":0},
					"secondary_window":{"used_percent":55,"limit_window_seconds":604800,"reset_after_seconds":0,"reset_at":1900000000}
				}
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	oldIssuer, oldUsage := chatgptIssuer, chatgptUsageURL
	chatgptIssuer = srv.URL
	chatgptUsageURL = srv.URL + "/usage"
	t.Cleanup(func() {
		chatgptIssuer, chatgptUsageURL = oldIssuer, oldUsage
	})

	// 1. 403 must NOT trigger refresh.
	usageStatus.Store(http.StatusForbidden)
	c := &core.Credentials{
		AccessToken:  "cg-old",
		RefreshToken: "cg-ref-old",
		ExpiresAt:    time.Now().Add(time.Hour).Unix(),
		AccountID:    "acct_1",
	}
	_, err := chatgptSub{}.Fetch(context.Background(), c)
	var he *HTTPError
	if !errors.As(err, &he) || he.Status != http.StatusForbidden {
		t.Fatalf("403 fetch err = %v, want HTTP 403", err)
	}
	if refreshes.Load() != 0 || c.RefreshToken != "cg-ref-old" {
		t.Fatalf("403 should not refresh: refreshes=%d creds=%+v", refreshes.Load(), c)
	}

	// 2. 401 refreshes token and parses windows including reset_after_seconds fallback.
	usageStatus.Store(http.StatusUnauthorized)
	before := time.Now().Unix()
	res, err := chatgptSub{}.Fetch(context.Background(), c)
	after := time.Now().Unix()
	if err != nil {
		t.Fatalf("401 refresh fetch failed: %v", err)
	}
	if refreshes.Load() != 1 || c.AccessToken != "cg-new" || c.RefreshToken != "cg-ref-new" {
		t.Fatalf("expected refresh, refreshes=%d creds=%+v", refreshes.Load(), c)
	}
	if res.Plan != "plus" || len(res.Quotas) != 2 {
		t.Fatalf("unexpected res: %+v", res)
	}
	got := map[string]core.Quota{}
	for _, q := range res.Quotas {
		got[q.Window] = q
	}
	if q := got["5h"]; q.UsedPercent != 30 || q.ResetsAt < before+600 || q.ResetsAt > after+600 {
		t.Fatalf("5h quota = %+v (want resets_at in [%d,%d])", q, before+600, after+600)
	}
	if q := got["7d"]; q.UsedPercent != 55 || q.ResetsAt != 1900000000 {
		t.Fatalf("7d quota = %+v", q)
	}
}
