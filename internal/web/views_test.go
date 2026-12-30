package web

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/Dukko/ai-usage-tracker/internal/core"
	"github.com/Dukko/ai-usage-tracker/internal/store"
)

func TestQuotaForecastEdgeCases(t *testing.T) {
	lvl := func(p float64) string {
		if p >= 90 {
			return "crit"
		}
		if p >= 70 {
			return "warn"
		}
		return "ok"
	}
	now := time.Now().Unix()

	for _, pct := range []float64{100, 120} {
		t.Run(fmt.Sprintf("at_%.0f_pct", pct), func(t *testing.T) {
			hist := []store.QuotaSample{{TS: now, UsedPercent: pct, ResetsAt: now + 3*3600}}
			msg, lv := quotaForecast("5h", hist, now+3*3600, lvl)
			if msg != "" || lv != "" {
				t.Fatalf("pct=%.0f: got (%q, %q), want (\"\", \"\")", pct, msg, lv)
			}
		})
	}

	t.Run("resetless_tiny_rate", func(t *testing.T) {
		hist := []store.QuotaSample{
			{TS: now - 10*86400, UsedPercent: 0},
			{TS: now, UsedPercent: 0.0001},
		}
		msg, lv := quotaForecast("custom", hist, 0, lvl)
		if msg != "" || lv != "" {
			t.Fatalf("resetless tiny rate: got (%q, %q), want (\"\", \"\")", msg, lv)
		}
	})

	t.Run("stale_sample_past_full", func(t *testing.T) {
		// 5h window: started at now-4h, 50% used at now-2h => 25%/h pace => estimated 100% now.
		hist := []store.QuotaSample{{TS: now - 2*3600, UsedPercent: 50, ResetsAt: now + 3600}}
		msg, lv := quotaForecast("5h", hist, now+3600, lvl)
		if msg != "" || lv != "" {
			t.Fatalf("stale sample at 100%% now: got (%q, %q), want (\"\", \"\")", msg, lv)
		}
	})

	t.Run("stale_sample_consistent_origin", func(t *testing.T) {
		// 5h window: started at now-2h30m, 50% used at now-30m => 25%/h => 62.5% now, hits 100% in ~1h30m (1h before reset).
		hist := []store.QuotaSample{{TS: now - 1800, UsedPercent: 50, ResetsAt: now + 2*3600 + 1800}}
		msg, lv := quotaForecast("5h", hist, now+2*3600+1800, lvl)
		if !strings.Contains(msg, "hits 100% in about 1h") || !strings.Contains(msg, "before it resets") || lv != "crit" {
			t.Fatalf("stale sample consistent origin: got (%q, %q), want hits 100%% in ~1h before reset and crit", msg, lv)
		}
	})

	t.Run("stale_sample_below_full", func(t *testing.T) {
		// 5h window: started at now-4h, 30% used at now-2h => 15%/h => 60% now, ~75% at reset (now+1h).
		hist := []store.QuotaSample{{TS: now - 2*3600, UsedPercent: 30, ResetsAt: now + 3600}}
		msg, lv := quotaForecast("5h", hist, now+3600, lvl)
		if !strings.Contains(msg, "about 75%") || lv != "warn" {
			t.Fatalf("stale sample below full: got (%q, %q), want about 75%% and warn", msg, lv)
		}
	})
}

func TestWindowStartMonthlyUTC(t *testing.T) {
	orig := time.Local
	time.Local = time.FixedZone("CST", -6*3600)
	t.Cleanup(func() { time.Local = orig })

	reset := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC).Unix()
	got, ok := windowStart("monthly", reset)
	want := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC).Unix()
	if !ok || got != want {
		t.Fatalf("windowStart(monthly, 2026-04-01Z) in CST = (%s, %v), want (%s, true)",
			time.Unix(got, 0).UTC().Format(time.RFC3339), ok,
			time.Unix(want, 0).UTC().Format(time.RFC3339))
	}
}

func TestSpendForecastEdgeCases(t *testing.T) {
	var s Server

	t.Run("tiny_spend_no_duration_overflow", func(t *testing.T) {
		days := make([]store.DayTotal, 31)
		now := time.Now().UTC()
		for i := range days {
			days[i].Day = now.AddDate(0, 0, -(30 - i)).Format(time.DateOnly)
		}
		days[len(days)-1].USD = 0.005 // rate = 0.005 / 7 per day => ~$100 limit lasts ~139,993 days

		reset := time.Date(now.Year(), 4, 2, 1, 0, 0, 0, time.UTC).Unix()
		orig := time.Local
		time.Local = time.FixedZone("CST", -6*3600)
		t.Cleanup(func() { time.Local = orig })

		f := s.spendForecast(days, 7, nil, []quotaView{{Detail: "$0.005 of $100.00", ResetsAt: reset}})
		if f.LimitHits {
			t.Fatalf("LimitHits = true for LimitDays=%.1f (Date=%q)", f.LimitDays, f.LimitDate)
		}
		if f.LimitDate != "" {
			t.Fatalf("LimitDate = %q, want empty when exceeding cap", f.LimitDate)
		}
		if f.LimitReset != "Apr 2" {
			t.Fatalf("LimitReset = %q, want UTC date %q", f.LimitReset, "Apr 2")
		}
		if f.LimitDays < 106751 {
			t.Fatalf("LimitDays = %.1f, expected > 106751", f.LimitDays)
		}

		// Resetless limit with the same tiny rate must also not overflow or mark LimitHits=true.
		fNoReset := s.spendForecast(days, 7, nil, []quotaView{{Detail: "$0.005 of $100.00", ResetsAt: 0}})
		if fNoReset.LimitHits || fNoReset.LimitDate != "" {
			t.Fatalf("resetless overflow: LimitHits=%v LimitDate=%q", fNoReset.LimitHits, fNoReset.LimitDate)
		}
	})

	t.Run("negative_and_huge_balance", func(t *testing.T) {
		days := make([]store.DayTotal, 31)
		now := time.Now().UTC()
		for i := range days {
			days[i].Day = now.AddDate(0, 0, -(30 - i)).Format(time.DateOnly)
			days[i].USD = 1.0
		}
		neg := -2.50
		if f := s.spendForecast(days, 7, &neg, nil); f.HasBalance {
			t.Fatalf("negative balance set HasBalance=true (days=%.1f, date=%q)", f.BalanceDays, f.BalanceDate)
		}
		huge := 100000.0 // 100,000 days > 3650 cap
		if f := s.spendForecast(days, 7, &huge, nil); f.HasBalance {
			t.Fatalf("huge balance set HasBalance=true (days=%.1f, date=%q)", f.BalanceDays, f.BalanceDate)
		}
	})

	t.Run("day1_of_31_day_month", func(t *testing.T) {
		prefix := time.Now().UTC().Format("2006-01-")
		days := make([]store.DayTotal, 31)
		for i := range days {
			days[i].Day = fmt.Sprintf("%s%02d", prefix, i+1)
			days[i].USD = 1
		}
		days[0].USD = 50
		f := s.spendForecast(days, 7, nil, nil)
		if f.SpentMonth != 80 {
			t.Fatalf("SpentMonth = %.2f, want 80.00", f.SpentMonth)
		}
	})
}

func TestBuildViewFetches31DaysAndDayBarsSignature(t *testing.T) {
	e := newEnv(t, Config{AdminPassword: "correct horse"})
	id, err := e.st.CreateAccount("OpenRouter", "openrouter", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	day31 := time.Now().UTC().AddDate(0, 0, -30).Format(time.DateOnly)
	if err := e.st.SaveResult(id, &core.Result{Costs: []core.DailyCost{{Day: day31, USD: 50}}}); err != nil {
		t.Fatal(err)
	}
	a, err := e.st.GetAccount(id)
	if err != nil {
		t.Fatal(err)
	}
	// Construct a Server reusing the test store via the same helper path.
	s := &Server{st: e.st}
	set, err := e.st.GetSettings()
	if err != nil {
		t.Fatal(err)
	}
	s.set.Store(&set)

	v, err := s.buildView(a, viewOpts{days: 30, basis: 7})
	if err != nil {
		t.Fatal(err)
	}
	if !v.AnyCost || v.Forecast == nil {
		t.Fatalf("expected day -30 (%s) to be fetched by buildView: AnyCost=%v Forecast=%v", day31, v.AnyCost, v.Forecast)
	}
	if bars := dayBars([]store.DayTotal{{Day: day31, USD: 50}}, true); len(bars) != 1 {
		t.Fatalf("dayBars returned %d bars, want 1", len(bars))
	}
}

func TestAccountMetaNoDBQueries(t *testing.T) {
	cases := []struct {
		provider   string
		lastErr    string
		wantLabel  string
		wantKind   string
		wantOAuth  bool
		wantSub    bool
		wantPush   bool
		wantSnap   bool
		wantAction bool
	}{
		{"claude-sub", "", "Claude subscription", "sub", true, true, false, false, false},
		{"openai-api", "bad key", "OpenAI API", "api", false, false, false, false, true},
		{"opencode", "", "OpenCode (local sessions)", "push", false, false, true, false, false},
		{"muse", "stale", "Muse", "sub", false, true, true, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.provider, func(t *testing.T) {
			v := accountMeta(store.Account{Name: tc.provider, Provider: tc.provider, LastError: tc.lastErr})
			if v.ProviderLabel != tc.wantLabel || v.Kind != tc.wantKind ||
				v.IsOAuth != tc.wantOAuth || v.IsSub != tc.wantSub ||
				v.IsPush != tc.wantPush || v.IsSnapshot != tc.wantSnap ||
				v.NeedsAction != tc.wantAction {
				t.Fatalf("accountMeta(%s) = %+v", tc.provider, v)
			}
		})
	}
}

func TestDailySparkline(t *testing.T) {
	if got := dailySparkline(nil, true); got != "" {
		t.Fatalf("nil days = %q, want empty", got)
	}
	if got := dailySparkline([]store.DayTotal{{Day: "2026-12-29", USD: 1}}, true); got != "" {
		t.Fatalf("1 day = %q, want empty", got)
	}
	zeros := []store.DayTotal{{Day: "2026-12-28"}, {Day: "2026-12-29"}}
	gotZero := string(dailySparkline(zeros, true))
	if !strings.Contains(gotZero, `class="spark spark-api"`) || !strings.Contains(gotZero, `aria-hidden="true"`) || !strings.Contains(gotZero, `spark-base`) {
		t.Fatalf("zero days sparkline = %q", gotZero)
	}
	pos := []store.DayTotal{
		{Day: "2026-12-27", USD: 1, Input: 100},
		{Day: "2026-12-28", USD: 4, Input: 400},
		{Day: "2026-12-29", USD: 2, Input: 200},
	}
	gotCost := string(dailySparkline(pos, true))
	gotTok := string(dailySparkline(pos, false))
	if !strings.Contains(gotCost, `<polyline points="`) || !strings.Contains(gotTok, `<polyline points="`) {
		t.Fatalf("missing polyline: cost=%q tok=%q", gotCost, gotTok)
	}
}

func TestShortMoney(t *testing.T) {
	for in, want := range map[float64]string{0: "$0.00", 1.17: "$1.17", 9.99: "$9.99", 10: "$10", 58.44: "$58", 1250: "$1.2k", 1500: "$1.5k"} {
		if got := shortMoney(in); got != want {
			t.Errorf("shortMoney(%v) = %q, want %q", in, got, want)
		}
	}
}

func TestBuildViewSkipChartsAndDaily(t *testing.T) {
	e := newEnv(t, Config{AdminPassword: "correct horse"})
	subID, apiID, _ := e.seed()
	sub, err := e.st.GetAccount(subID)
	if err != nil {
		t.Fatal(err)
	}
	api, err := e.st.GetAccount(apiID)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{st: e.st}
	set, err := e.st.GetSettings()
	if err != nil {
		t.Fatal(err)
	}
	s.set.Store(&set)

	v, err := s.buildView(api, viewOpts{days: 30, skipCharts: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Quotas) != 1 {
		t.Fatalf("api quotas len = %d, want 1", len(v.Quotas))
	}
	if v.Quotas[0].Peak != 0 || v.Quotas[0].Forecast != "" || v.Quotas[0].FcLevel != "" || v.Quotas[0].Chart != "" {
		t.Fatalf("skipCharts populated quota history/chart fields: %+v", v.Quotas[0])
	}
	if v.Spark != "" || v.SparkLabel != "" || v.ActivitySpark != "" || v.Bars != nil || v.Forecast != nil || v.daily != nil {
		t.Fatalf("skipCharts populated chart/forecast/daily fields: spark=%q activity=%q bars=%d fc=%v daily=%d",
			v.Spark, v.ActivitySpark, len(v.Bars), v.Forecast, len(v.daily))
	}
	if !v.AnyCost || v.CostToday <= 0 || v.CostRange <= 0 || v.TokensRange <= 0 {
		t.Fatalf("skipCharts dropped summary totals: any=%v today=%v range=%v tok=%d",
			v.AnyCost, v.CostToday, v.CostRange, v.TokensRange)
	}

	ov, err := s.buildView(api, viewOpts{days: 30})
	if err != nil {
		t.Fatal(err)
	}
	if ov.ActivitySpark == "" {
		t.Fatalf("overview buildView missing ActivitySpark")
	}

	sv, err := s.buildView(sub, viewOpts{days: 30, skipCharts: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(sv.Quotas) != 2 {
		t.Fatalf("sub quotas len = %d, want 2", len(sv.Quotas))
	}
	for _, q := range sv.Quotas {
		if q.Peak != 0 || q.Forecast != "" || q.Chart != "" {
			t.Fatalf("skipCharts populated sub quota chart fields: %+v", q)
		}
	}
	if sv.Spark != "" || sv.SparkLabel != "" {
		t.Fatalf("skipCharts populated sub sparkline: %q %q", sv.Spark, sv.SparkLabel)
	}

	dv, err := s.buildView(api, viewOpts{days: 30, detail: true, basis: 7})
	if err != nil {
		t.Fatal(err)
	}
	if len(dv.daily) != 31 {
		t.Fatalf("detail buildView daily len = %d, want 31", len(dv.daily))
	}
	if dv.Forecast == nil {
		t.Fatal("detail buildView Forecast is nil")
	}
	if dv.Quotas[0].Peak <= 0 || dv.Quotas[0].Chart == "" {
		t.Fatalf("detail buildView missing quota history/chart: %+v", dv.Quotas[0])
	}
}

func TestAccountTemplateDetailsPanel(t *testing.T) {
	const museToken = "test-muse-token"
	e := newEnv(t, Config{AdminPassword: "correct horse", MuseToken: museToken})
	subID, apiID, pushID := e.seed()

	recorded := time.Now().UTC().Truncate(time.Second)
	resets := recorded.Add(5 * 24 * time.Hour)
	payload := fmt.Sprintf(`{"source":"muse","recorded_at":%q,"plan":"free",
		"weekly_limit":{"percent_used":12,"resets_at":%q}}`,
		recorded.Format(time.RFC3339), resets.Format(time.RFC3339))
	if w := musePost(t, e, museToken, payload); w.Code != 201 {
		t.Fatalf("muse push: %d %s", w.Code, w.Body.String())
	}
	museAcct, err := e.st.FindAccountByProvider("muse")
	if err != nil {
		t.Fatal(err)
	}

	c := e.login("admin", "correct horse", "10.0.0.1")
	for _, tc := range []struct {
		name string
		id   int64
		want []string
	}{
		{"sub", subID, []string{"Details", "Claude subscription", "Subscription sign-in (OAuth)", "Checked", "Added"}},
		{"muse", museAcct.ID, []string{"Details", "Muse", "Pushed by Muse with MUSE_INGEST_TOKEN", "when Muse pushes a snapshot", "Added"}},
		{"api", apiID, []string{"Details", "OpenRouter", "API key", "Added"}},
		{"push", pushID, []string{"Details", "OpenCode (local sessions)", "Push token, sent from your machine", "when your machine pushes", "Added"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := e.do("GET", fmt.Sprintf("/accounts/%d", tc.id), "10.0.0.1", c, nil)
			if w.Code != 200 {
				t.Fatalf("status %d: %s", w.Code, w.Body.String())
			}
			body := w.Body.String()
			for _, want := range tc.want {
				if !strings.Contains(body, want) {
					t.Errorf("account %s page missing %q", tc.name, want)
				}
			}
		})
	}
}

func TestEstimatedCostMixedPricedAndUnpriced(t *testing.T) {
	e := newEnv(t, Config{AdminPassword: "correct horse"})
	id, err := e.st.CreateAccount("OpenCode laptop", "opencode", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	today := time.Now().UTC().Format(time.DateOnly)
	if err := e.st.SaveResult(id, &core.Result{
		Costs: []core.DailyCost{{Day: today, USD: 0}},
		Usage: []core.DailyUsage{
			{Day: today, Model: "anthropic/claude-sonnet-4-5", Input: 1_000_000, Output: 500_000, Requests: 3}, // $3 + $7.50 = $10.50
			{Day: today, Model: "ollama/local-unpriced", Input: 500_000, Requests: 2},
		},
	}); err != nil {
		t.Fatal(err)
	}
	acct, err := e.st.GetAccount(id)
	if err != nil {
		t.Fatal(err)
	}

	v, err := e.s.buildView(acct, viewOpts{days: 30, detail: true})
	if err != nil {
		t.Fatal(err)
	}
	if v.AnyCost || v.CostRange != 0 || v.CostToday != 0 {
		t.Fatalf("billed spend touched: AnyCost=%v CostRange=%v CostToday=%v", v.AnyCost, v.CostRange, v.CostToday)
	}
	if !v.AnyEstCost {
		t.Fatal("expected AnyEstCost == true")
	}
	if math.Abs(v.EstCostToday-10.50) >= 1e-6 {
		t.Fatalf("EstCostToday = %v, want 10.50", v.EstCostToday)
	}
	if math.Abs(v.EstCostRange-10.50) >= 1e-6 {
		t.Fatalf("EstCostRange = %v, want 10.50", v.EstCostRange)
	}
	if v.UnpricedModels != 1 {
		t.Fatalf("UnpricedModels = %d, want 1", v.UnpricedModels)
	}
	if !v.estHasDay[today] || math.Abs(v.estDaily[today]-10.50) >= 1e-6 {
		t.Fatalf("estDaily[%s] = (%v, %v), want (10.50, true)", today, v.estDaily[today], v.estHasDay[today])
	}
}

func TestBuildDetailChartEstMetric(t *testing.T) {
	yesterday := time.Now().UTC().AddDate(0, 0, -1).Format(time.DateOnly)
	today := time.Now().UTC().Format(time.DateOnly)
	rows := []dayRow{
		{DayTotal: store.DayTotal{Day: yesterday, Input: 1000}, EstUSD: 1.25, HasEst: true},
		{DayTotal: store.DayTotal{Day: today, Input: 2000}, EstUSD: 4.50, HasEst: true},
	}

	c := buildDetailChart(rows, "est", nil)
	if c.Metric != "est. API cost" {
		t.Fatalf("Metric = %q, want %q", c.Metric, "est. API cost")
	}
	if c.HasFc {
		t.Fatal("HasFc = true, want false for est metric")
	}
	if len(c.Bars) != len(rows) {
		t.Fatalf("Bars len = %d, want %d", len(c.Bars), len(rows))
	}
	if !strings.Contains(c.Bars[0].Title, "$1.25") {
		t.Errorf("bar 0 title = %q, want $1.25", c.Bars[0].Title)
	}
	if !strings.Contains(c.Bars[1].Title, "$4.50") {
		t.Errorf("bar 1 title = %q, want $4.50", c.Bars[1].Title)
	}

	// Even when a billed spend forecast is passed, est metric must omit forecast bars.
	c2 := buildDetailChart(rows, "est", &spendForecast{Basis: 7, Rate: 5.0})
	if c2.HasFc || len(c2.Bars) != len(rows) {
		t.Fatalf("est metric with non-nil forecast: HasFc=%v bars=%d", c2.HasFc, len(c2.Bars))
	}
}

