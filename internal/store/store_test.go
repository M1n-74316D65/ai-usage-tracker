package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dukko/ai-usage-tracker/internal/core"
)

func TestSaveAndAggregate(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	id, err := st.CreateAccount("a", "anthropic-api", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	today := time.Now().UTC().Format(time.DateOnly)
	res := &core.Result{
		Usage: []core.DailyUsage{
			{Day: today, Model: "m1", Input: 10, Output: 5},
			{Day: today, Model: "m2", Input: 1, CacheRead: 100},
		},
		Costs:  []core.DailyCost{{Day: today, USD: 1.5}},
		Quotas: []core.Quota{{Window: "5h", UsedPercent: 42}},
		Plan:   "max",
	}
	// Saving twice must upsert, not double count.
	for range 2 {
		if err := st.SaveResult(id, res); err != nil {
			t.Fatal(err)
		}
	}
	days, err := st.DailyTotals(id, 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(days) != 30 {
		t.Fatalf("want 30 days, got %d", len(days))
	}
	last := days[29]
	if last.Day != today || last.USD != 1.5 || last.Tokens() != 116 {
		t.Errorf("unexpected today total: %+v", last)
	}
	q, err := st.LatestQuotas(id)
	if err != nil || len(q) != 1 || q[0].UsedPercent != 42 {
		t.Errorf("quotas = %+v, %v", q, err)
	}
	a, _ := st.GetAccount(id)
	if a.Plan != "max" || a.LastPoll == 0 {
		t.Errorf("account not updated: %+v", a)
	}
	if err := st.DeleteAccount(id); err != nil {
		t.Fatal(err)
	}
	if days, _ := st.DailyTotals(id, 1); days[0].Tokens() != 0 {
		t.Error("cascade delete failed")
	}
}

func TestMuseSnapshotAppendAndMerge(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	id, err := st.CreateAccount("Muse", "muse", []byte{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second)
	pct12, pct1, pct2, pct20 := 12.0, 1.0, 2.0, 20.0
	left := int64(1_900_000_000)
	reset := now.Add(5 * 24 * time.Hour).Unix()
	full := core.MuseSnapshot{Source: "muse", RecordedAt: now.Unix(), Plan: "free", WeeklyPercent: &pct12,
		WeeklyResetsAt: reset, AdditionalPercent: &pct1, AdditionalTokensRemaining: &left}
	got, created, err := st.SaveMuseSnapshot(id, full)
	if err != nil || !created {
		t.Fatalf("first push: created=%v err=%v", created, err)
	}
	if got.RecordedAt != now.Unix() || got.Plan != "free" {
		t.Errorf("stored snapshot = %+v", got)
	}
	check := func(step string, wantWeekly, wantAdditional float64, wantDetail bool) {
		t.Helper()
		quotas, err := st.LatestQuotas(id)
		if err != nil {
			t.Fatal(err)
		}
		if len(quotas) != 2 {
			t.Fatalf("%s: want 2 quota windows, got %+v", step, quotas)
		}
		var weekly, additional core.Quota
		for _, q := range quotas {
			switch q.Window {
			case "weekly":
				weekly = q
			case "additional tokens":
				additional = q
			}
		}
		if weekly.UsedPercent != wantWeekly || weekly.ResetsAt != reset {
			t.Errorf("%s: weekly = %+v", step, weekly)
		}
		if additional.UsedPercent != wantAdditional {
			t.Errorf("%s: additional = %+v", step, additional)
		}
		if wantDetail != strings.Contains(additional.Detail, "1.90B tokens left (approximate)") {
			t.Errorf("%s: detail = %q", step, additional.Detail)
		}
	}
	check("first push", 12, 1, true)

	// The same reading again is not stored twice.
	_, created, err = st.SaveMuseSnapshot(id, full)
	if err != nil || created {
		t.Fatalf("duplicate push: created=%v err=%v", created, err)
	}
	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM muse_snapshots WHERE account_id = ?`, id).Scan(&n); err != nil || n != 1 {
		t.Errorf("after duplicate: %d snapshots, %v", n, err)
	}
	check("after duplicate", 12, 1, true)

	// A partial push keeps the last known weekly window and token figure.
	later := now.Add(6 * time.Hour)
	partial := core.MuseSnapshot{Source: "muse", RecordedAt: later.Unix(), Plan: "power",
		AdditionalPercent: &pct2}
	if _, created, err := st.SaveMuseSnapshot(id, partial); err != nil || !created {
		t.Fatalf("partial push: created=%v err=%v", created, err)
	}
	check("partial push", 12, 2, true)

	// A new weekly value without a new reset time keeps the old reset.
	latest := later.Add(6 * time.Hour)
	if _, _, err := st.SaveMuseSnapshot(id, core.MuseSnapshot{Source: "muse", RecordedAt: latest.Unix(),
		WeeklyPercent: &pct20}); err != nil {
		t.Fatal(err)
	}
	check("weekly update", 20, 2, true)
	hist, err := st.QuotaHistory(id, "weekly", time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 3 || hist[0].UsedPercent != 12 || hist[2].UsedPercent != 20 {
		t.Errorf("weekly history = %+v", hist)
	}
	if err := st.DeleteAccount(id); err != nil {
		t.Fatal(err)
	}
	if quotas, _ := st.LatestQuotas(id); len(quotas) != 0 {
		t.Error("muse snapshots were not removed with the account")
	}
}

func TestOpenSpecialPathChars(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a#b?c")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "t.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	id, err := st.CreateAccount("special", "anthropic-api", []byte("k"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := st.GetAccount(id)
	if err != nil || got.Name != "special" {
		t.Fatalf("GetAccount = %+v, %v", got, err)
	}
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("expected database file at %q: %v", dbPath, err)
	}
}

func TestNoRedundantMuseIndex(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='muse_snapshots_idx'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("expected muse_snapshots_idx to be absent, got count %d", n)
	}
}

func TestModelTotalsExcludesFutureDays(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	id, err := st.CreateAccount("a", "anthropic-api", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	today := now.Format(time.DateOnly)
	tomorrow := now.AddDate(0, 0, 1).Format(time.DateOnly)
	res := &core.Result{
		Usage: []core.DailyUsage{
			{Day: today, Model: "today-model", Input: 10, Output: 5, Requests: 1},
			{Day: tomorrow, Model: "future-model", Input: 100, Output: 50, Requests: 2},
		},
	}
	if err := st.SaveResult(id, res); err != nil {
		t.Fatal(err)
	}
	models, err := st.ModelTotals(id, 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 1 || models[0].Model != "today-model" || models[0].Tokens() != 15 {
		t.Errorf("ModelTotals(30) = %+v, want only today-model (15 tokens)", models)
	}
	daily, err := st.DailyTotals(id, 30)
	if err != nil {
		t.Fatal(err)
	}
	var sum int64
	for _, d := range daily {
		sum += d.Tokens()
	}
	if sum != 15 {
		t.Errorf("DailyTotals(30) token sum = %d, want 15", sum)
	}
	if got, err := st.DailyTotals(id, 0); err != nil || len(got) != 0 {
		t.Errorf("DailyTotals(0) = %+v, %v; want empty slice, nil", got, err)
	}
	if got, err := st.ModelTotals(id, 0); err != nil || len(got) != 0 {
		t.Errorf("ModelTotals(0) = %+v, %v; want empty slice, nil", got, err)
	}
}

func TestMuseSnapshotOutOfOrderAndExpired(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	id, err := st.CreateAccount("Muse", "muse", []byte{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	t2 := now
	t1 := now.Add(-6 * time.Hour)
	tOld := now.Add(-100 * 24 * time.Hour)
	reset2 := now.Add(5 * 24 * time.Hour).Unix()
	pct40, pct5, pct10 := 40.0, 5.0, 10.0
	tokens1B := int64(1_000_000_000)

	// Push newer snapshot T2 first.
	if _, created, err := st.SaveMuseSnapshot(id, core.MuseSnapshot{
		Source:                    "muse",
		RecordedAt:                t2.Unix(),
		ReceivedAt:                t2.Unix(),
		Plan:                      "power",
		WeeklyPercent:             &pct40,
		WeeklyResetsAt:            reset2,
		AdditionalPercent:         &pct5,
		AdditionalTokensRemaining: &tokens1B,
	}); err != nil || !created {
		t.Fatalf("save T2: created=%v err=%v", created, err)
	}

	// Push delayed/backfill snapshot T1 with older plan and omitted fields.
	if _, created, err := st.SaveMuseSnapshot(id, core.MuseSnapshot{
		Source:        "muse",
		RecordedAt:    t1.Unix(),
		ReceivedAt:    t1.Unix(),
		Plan:          "free",
		WeeklyPercent: &pct10,
	}); err != nil || !created {
		t.Fatalf("save T1: created=%v err=%v", created, err)
	}

	a, err := st.GetAccount(id)
	if err != nil {
		t.Fatal(err)
	}
	if a.Plan != "power" {
		t.Errorf("accounts.plan = %q, want %q (backfill must not revert plan)", a.Plan, "power")
	}
	if a.LastPoll != t2.Unix() {
		t.Errorf("accounts.last_poll = %d, want %d (must keep MAX)", a.LastPoll, t2.Unix())
	}

	quotas, err := st.LatestQuotas(id)
	if err != nil {
		t.Fatal(err)
	}
	byWin := map[string]core.Quota{}
	for _, q := range quotas {
		byWin[q.Window] = q
	}
	if len(byWin) != 2 || byWin["weekly"].UsedPercent != 40 || byWin["additional tokens"].UsedPercent != 5 {
		t.Errorf("LatestQuotas = %+v, want weekly=40 and additional=5", quotas)
	}

	addHist, err := st.QuotaHistory(id, "additional tokens", time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(addHist) != 1 || addHist[0].TS != t2.Unix() {
		t.Errorf("additional tokens history = %+v, want only T2", addHist)
	}

	weekHist, err := st.QuotaHistory(id, "weekly", time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(weekHist) != 2 {
		t.Fatalf("weekly history = %+v, want 2 samples", weekHist)
	}
	if weekHist[0].TS != t1.Unix() || weekHist[0].UsedPercent != 10 || weekHist[0].ResetsAt != 0 {
		t.Errorf("weekly history[0] = %+v, want TS=%d Used=10 ResetsAt=0", weekHist[0], t1.Unix())
	}
	if weekHist[1].TS != t2.Unix() || weekHist[1].UsedPercent != 40 || weekHist[1].ResetsAt != reset2 {
		t.Errorf("weekly history[1] = %+v, want TS=%d Used=40 ResetsAt=%d", weekHist[1], t2.Unix(), reset2)
	}

	// Push expired snapshot beyond default 90-day retention.
	_, created, err := st.SaveMuseSnapshot(id, core.MuseSnapshot{
		Source:        "muse",
		RecordedAt:    tOld.Unix(),
		ReceivedAt:    now.Unix(),
		Plan:          "expired",
		WeeklyPercent: &pct10,
	})
	if !errors.Is(err, ErrExpiredSnapshot) || created {
		t.Errorf("save T_old: created=%v err=%v; want false, ErrExpiredSnapshot", created, err)
	}
	a, _ = st.GetAccount(id)
	if a.Plan != "power" {
		t.Errorf("accounts.plan after expired push = %q, want %q", a.Plan, "power")
	}
	var count int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM muse_snapshots WHERE account_id = ?`, id).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Errorf("muse_snapshots count = %d, want 2", count)
	}
}

func TestSaveResultClearPlan(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	id, err := st.CreateAccount("or", "openrouter", []byte("k"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveResult(id, &core.Result{Plan: "free tier"}); err != nil {
		t.Fatal(err)
	}
	if a, _ := st.GetAccount(id); a.Plan != "free tier" {
		t.Fatalf("plan = %q, want %q", a.Plan, "free tier")
	}
	// Empty Plan without ClearPlan preserves the existing plan.
	if err := st.SaveResult(id, &core.Result{}); err != nil {
		t.Fatal(err)
	}
	if a, _ := st.GetAccount(id); a.Plan != "free tier" {
		t.Fatalf("plan = %q, want %q (preserved)", a.Plan, "free tier")
	}
	// Empty Plan with ClearPlan clears the stored plan.
	if err := st.SaveResult(id, &core.Result{ClearPlan: true}); err != nil {
		t.Fatal(err)
	}
	if a, _ := st.GetAccount(id); a.Plan != "" {
		t.Fatalf("plan = %q, want empty string", a.Plan)
	}
	// Non-empty Plan takes precedence over ClearPlan.
	if err := st.SaveResult(id, &core.Result{Plan: "pro", ClearPlan: true}); err != nil {
		t.Fatal(err)
	}
	if a, _ := st.GetAccount(id); a.Plan != "pro" {
		t.Fatalf("plan = %q, want %q", a.Plan, "pro")
	}
}

func TestAccountNavSummaries(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	empty, err := st.AccountNavSummaries(30)
	if err != nil {
		t.Fatalf("empty AccountNavSummaries: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("empty len = %d, want 0", len(empty))
	}

	subID, err := st.CreateAccount("claude max", "claude-sub", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	apiID, err := st.CreateAccount("OpenRouter", "openrouter", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	pushID, err := st.CreateAccount("opencode desktop", "opencode", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	freshID, err := st.CreateAccount("zeta fresh", "openai-api", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}

	// Older higher snapshot must be ignored; same-second duplicate uses MAX(rowid).
	oldTS := time.Now().UTC().Add(-time.Hour).Unix()
	newTS := time.Now().UTC().Truncate(time.Second).Unix()
	if _, err := st.db.Exec(`INSERT INTO quota_snapshots(account_id, ts, win, used_percent, resets_at, detail) VALUES
		(?, ?, '5h', 99, 0, ''),
		(?, ?, '5h', 55, 0, ''),
		(?, ?, '5h', 82, 0, ''),
		(?, ?, '7d', 41, 0, '')`,
		subID, oldTS, subID, newTS, subID, newTS, subID, newTS); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	today := now.Format(time.DateOnly)
	yesterday := now.AddDate(0, 0, -1).Format(time.DateOnly)
	tooOld := now.AddDate(0, 0, -30).Format(time.DateOnly)
	future := now.AddDate(0, 0, 1).Format(time.DateOnly)
	if err := st.SaveResult(apiID, &core.Result{
		Costs: []core.DailyCost{
			{Day: today, USD: 2.5},
			{Day: yesterday, USD: 10.0},
			{Day: tooOld, USD: 99.0},
			{Day: future, USD: 50.0},
		},
		Usage: []core.DailyUsage{
			{Day: today, Model: "m", Input: 100, Output: 50},
			{Day: tooOld, Model: "m", Input: 9000},
			{Day: future, Model: "m", Input: 5000},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveResult(pushID, &core.Result{
		Usage: []core.DailyUsage{{Day: today, Model: "m", Input: 700, Output: 300}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordError(pushID, "token expired"); err != nil {
		t.Fatal(err)
	}

	got, err := st.AccountNavSummaries(30)
	if err != nil {
		t.Fatalf("AccountNavSummaries(30): %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("len = %d, want 4: %+v", len(got), got)
	}
	// Ordered by name COLLATE NOCASE.
	wantOrder := []int64{subID, pushID, apiID, freshID}
	for i, wantID := range wantOrder {
		if got[i].ID != wantID {
			t.Fatalf("order[%d] = %+v, want ID %d", i, got[i], wantID)
		}
	}
	if !got[0].HasQuota || got[0].PeakQuota != 82 {
		t.Errorf("sub = %+v, want HasQuota=true PeakQuota=82", got[0])
	}
	if got[1].LastError != "token expired" || got[1].TokensRange != 1000 {
		t.Errorf("push = %+v, want error + 1000 tokens", got[1])
	}
	if got[2].CostRange != 12.5 || got[2].TokensRange != 150 || got[2].HasQuota {
		t.Errorf("api = %+v, want CostRange=12.5 TokensRange=150 HasQuota=false", got[2])
	}
	if got[3].HasQuota || got[3].CostRange != 0 || got[3].TokensRange != 0 {
		t.Errorf("fresh = %+v, want zeroes", got[3])
	}
}
