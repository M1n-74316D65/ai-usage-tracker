package web

import (
	"fmt"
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
