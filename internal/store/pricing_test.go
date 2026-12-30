package store

import (
	"errors"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Dukko/ai-usage-tracker/internal/core"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func floatPtr(v float64) *float64 { return &v }

func TestReplaceCatalogPrices(t *testing.T) {
	st := openTestStore(t)

	override := core.ModelPrice{
		Model:      "claude-sonnet-4-5",
		Input:      9.0,
		Output:     45.0,
		CacheRead:  floatPtr(0.5),
		CacheWrite: nil,
		UpdatedAt:  1700000001,
	}
	if err := st.UpsertPriceOverride(override); err != nil {
		t.Fatalf("UpsertPriceOverride: %v", err)
	}

	initial := []core.ModelPrice{
		{Model: "claude-sonnet-4-5", Input: 3.0, Output: 15.0, CacheRead: floatPtr(0.3), CacheWrite: floatPtr(3.75), UpdatedAt: 1700000010},
		{Model: "gpt-4o", Input: 2.5, Output: 10.0, CacheRead: floatPtr(1.25), UpdatedAt: 1700000010},
	}
	if err := st.ReplaceCatalogPrices(initial); err != nil {
		t.Fatalf("ReplaceCatalogPrices initial: %v", err)
	}

	replacement := []core.ModelPrice{
		{Model: "  GPT-4.1  ", Input: 2.0, Output: 8.0, CacheRead: floatPtr(0.0), UpdatedAt: 1700000020},
	}
	if err := st.ReplaceCatalogPrices(replacement); err != nil {
		t.Fatalf("ReplaceCatalogPrices replacement: %v", err)
	}

	catalog, err := st.ListModelPrices(core.PriceSourceCatalog)
	if err != nil {
		t.Fatalf("ListModelPrices catalog: %v", err)
	}
	if len(catalog) != 1 {
		t.Fatalf("want 1 catalog price, got %+v", catalog)
	}
	gotCat := catalog[0]
	if gotCat.Model != "gpt-4.1" || gotCat.Source != core.PriceSourceCatalog || gotCat.Input != 2.0 || gotCat.Output != 8.0 || gotCat.UpdatedAt != 1700000020 {
		t.Fatalf("unexpected catalog entry: %+v", gotCat)
	}
	if gotCat.CacheRead == nil || *gotCat.CacheRead != 0.0 {
		t.Fatalf("want CacheRead=&0.0, got %v", gotCat.CacheRead)
	}
	if gotCat.CacheWrite != nil {
		t.Fatalf("want CacheWrite=nil, got %v", *gotCat.CacheWrite)
	}

	overrides, err := st.ListModelPrices(core.PriceSourceOverride)
	if err != nil {
		t.Fatalf("ListModelPrices override: %v", err)
	}
	if len(overrides) != 1 {
		t.Fatalf("want 1 override price, got %+v", overrides)
	}
	gotOv := overrides[0]
	if gotOv.Model != "claude-sonnet-4-5" || gotOv.Source != core.PriceSourceOverride || gotOv.Input != 9.0 || gotOv.Output != 45.0 || gotOv.UpdatedAt != 1700000001 {
		t.Fatalf("override mutated: %+v", gotOv)
	}
	if gotOv.CacheRead == nil || *gotOv.CacheRead != 0.5 || gotOv.CacheWrite != nil {
		t.Fatalf("override cache rates mutated: %+v", gotOv)
	}

	// Nil and empty slices must error without wiping existing catalog rows.
	if err := st.ReplaceCatalogPrices(nil); err == nil {
		t.Fatal("expected error for nil catalog slice")
	}
	if err := st.ReplaceCatalogPrices([]core.ModelPrice{}); err == nil {
		t.Fatal("expected error for empty catalog slice")
	}
	// An invalid entry inside a batch must roll back without wiping existing rows.
	if err := st.ReplaceCatalogPrices([]core.ModelPrice{
		{Model: "valid-model", Input: 1, Output: 2},
		{Model: "bad-model", Input: -1, Output: 2},
	}); err == nil {
		t.Fatal("expected error for invalid catalog entry")
	}

	catalogAfter, err := st.ListModelPrices(core.PriceSourceCatalog)
	if err != nil {
		t.Fatalf("ListModelPrices catalog after rejected replaces: %v", err)
	}
	if len(catalogAfter) != 1 || catalogAfter[0].Model != "gpt-4.1" {
		t.Fatalf("existing catalog rows were wiped: %+v", catalogAfter)
	}

	// Listing with empty source returns both catalog and override ordered by model COLLATE NOCASE, source.
	all, err := st.ListModelPrices("")
	if err != nil {
		t.Fatalf("ListModelPrices all: %v", err)
	}
	if len(all) != 2 || all[0].Model != "claude-sonnet-4-5" || all[1].Model != "gpt-4.1" {
		t.Fatalf("unexpected all prices: %+v", all)
	}
}

func TestPriceOverrideCRUD(t *testing.T) {
	st := openTestStore(t)

	// Insert with nil cache rates and mixed-case whitespace model key.
	if err := st.UpsertPriceOverride(core.ModelPrice{
		Model:      "  Claude-Opus-4  ",
		Input:      15.0,
		Output:     75.0,
		CacheRead:  nil,
		CacheWrite: floatPtr(0.0),
	}); err != nil {
		t.Fatalf("UpsertPriceOverride nil/zero: %v", err)
	}

	got, err := st.ListModelPrices(core.PriceSourceOverride)
	if err != nil {
		t.Fatalf("ListModelPrices: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("want 1 override, got %d", len(got))
	}
	if got[0].Model != "claude-opus-4" {
		t.Fatalf("want normalized model claude-opus-4, got %q", got[0].Model)
	}
	if got[0].Source != core.PriceSourceOverride {
		t.Fatalf("want source override, got %q", got[0].Source)
	}
	if got[0].CacheRead != nil {
		t.Fatalf("want CacheRead=nil, got %v", *got[0].CacheRead)
	}
	if got[0].CacheWrite == nil || *got[0].CacheWrite != 0.0 {
		t.Fatalf("want CacheWrite=&0.0, got %v", got[0].CacheWrite)
	}
	if got[0].UpdatedAt == 0 {
		t.Fatal("expected UpdatedAt to default to current unix timestamp")
	}

	// Update existing override swapping nil and &0.0.
	if err := st.UpsertPriceOverride(core.ModelPrice{
		Model:      "CLAUDE-OPUS-4",
		Input:      10.0,
		Output:     50.0,
		CacheRead:  floatPtr(0.0),
		CacheWrite: nil,
		UpdatedAt:  1700000123,
	}); err != nil {
		t.Fatalf("UpsertPriceOverride update: %v", err)
	}
	got, err = st.ListModelPrices(core.PriceSourceOverride)
	if err != nil || len(got) != 1 {
		t.Fatalf("ListModelPrices after update: %+v, %v", got, err)
	}
	if got[0].Input != 10.0 || got[0].Output != 50.0 || got[0].UpdatedAt != 1700000123 {
		t.Fatalf("unexpected updated override: %+v", got[0])
	}
	if got[0].CacheRead == nil || *got[0].CacheRead != 0.0 {
		t.Fatalf("want CacheRead=&0.0, got %v", got[0].CacheRead)
	}
	if got[0].CacheWrite != nil {
		t.Fatalf("want CacheWrite=nil, got %v", *got[0].CacheWrite)
	}

	// Reject invalid overrides.
	invalid := []core.ModelPrice{
		{Model: "", Input: 1, Output: 2},
		{Model: "   ", Input: 1, Output: 2},
		{Model: strings.Repeat("a", 301), Input: 1, Output: 2},
		{Model: "m", Input: -0.01, Output: 2},
		{Model: "m", Input: 1, Output: -2},
		{Model: "m", Input: math.NaN(), Output: 2},
		{Model: "m", Input: 1, Output: math.Inf(1)},
		{Model: "m", Input: 1, Output: 2, CacheRead: floatPtr(-0.1)},
		{Model: "m", Input: 1, Output: 2, CacheWrite: floatPtr(math.NaN())},
		{Model: "m", Input: 1, Output: 2, CacheRead: floatPtr(math.Inf(-1))},
	}
	for i, tc := range invalid {
		if err := st.UpsertPriceOverride(tc); err == nil {
			t.Errorf("case %d (%+v): expected error, got nil", i, tc)
		}
	}

	// Delete using unnormalized key.
	if err := st.DeletePriceOverride("  Claude-Opus-4 "); err != nil {
		t.Fatalf("DeletePriceOverride: %v", err)
	}
	got, err = st.ListModelPrices(core.PriceSourceOverride)
	if err != nil || len(got) != 0 {
		t.Fatalf("want 0 overrides after delete, got %+v, %v", got, err)
	}

	// Deleting a missing model returns ErrNotFound.
	if err := st.DeletePriceOverride("does-not-exist"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestPricingSyncStatus(t *testing.T) {
	st := openTestStore(t)

	syncedAt, lastErr, err := st.GetPricingSyncStatus()
	if err != nil {
		t.Fatalf("default GetPricingSyncStatus: %v", err)
	}
	if syncedAt != 0 || lastErr != "" {
		t.Fatalf("want default (0, \"\"), got (%d, %q)", syncedAt, lastErr)
	}

	if err := st.SetPricingSyncStatus(1700000000, ""); err != nil {
		t.Fatalf("SetPricingSyncStatus success: %v", err)
	}
	syncedAt, lastErr, err = st.GetPricingSyncStatus()
	if err != nil || syncedAt != 1700000000 || lastErr != "" {
		t.Fatalf("after success: got (%d, %q, %v)", syncedAt, lastErr, err)
	}

	if err := st.SetPricingSyncStatus(1700000000, "upstream 503"); err != nil {
		t.Fatalf("SetPricingSyncStatus error: %v", err)
	}
	syncedAt, lastErr, err = st.GetPricingSyncStatus()
	if err != nil || syncedAt != 1700000000 || lastErr != "upstream 503" {
		t.Fatalf("after error: got (%d, %q, %v)", syncedAt, lastErr, err)
	}

	settings, err := st.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	if settings != DefaultSettings {
		t.Fatalf("pricing keys affected GetSettings(): got %+v, want %+v", settings, DefaultSettings)
	}
}

func TestDailyUsageRowsAndObservedModels(t *testing.T) {
	st := openTestStore(t)

	id1, err := st.CreateAccount("acct1", "anthropic-api", []byte("a"))
	if err != nil {
		t.Fatal(err)
	}
	id2, err := st.CreateAccount("acct2", "openai-api", []byte("b"))
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	today := now.Format(time.DateOnly)
	sixDaysAgo := now.AddDate(0, 0, -6).Format(time.DateOnly)
	sevenDaysAgo := now.AddDate(0, 0, -7).Format(time.DateOnly)
	tomorrow := now.AddDate(0, 0, 1).Format(time.DateOnly)

	err = st.SaveResult(id1, &core.Result{
		Usage: []core.DailyUsage{
			{Day: sevenDaysAgo, Model: "old-model", Input: 100, Output: 10},
			{Day: sixDaysAgo, Model: "ModelB", Input: 200, Output: 20, CacheRead: 30, CacheWrite: 40, Requests: 2},
			{Day: today, Model: "modela", Input: 300, Output: 30, CacheRead: 50, CacheWrite: 60, Requests: 3},
			{Day: today, Model: "ModelB", Input: 400, Output: 40, Requests: 4},
			{Day: tomorrow, Model: "future-model", Input: 500, Output: 50},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	err = st.SaveResult(id2, &core.Result{
		Usage: []core.DailyUsage{
			{Day: today, Model: "modela", Input: 10, Output: 1},
			{Day: today, Model: "Zeta", Input: 20, Output: 2},
			{Day: today, Model: "alpha", Input: 30, Output: 3},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	rows, err := st.DailyUsageRows(id1, 7)
	if err != nil {
		t.Fatalf("DailyUsageRows: %v", err)
	}
	wantRows := []core.DailyUsage{
		{Day: sixDaysAgo, Model: "ModelB", Input: 200, Output: 20, CacheRead: 30, CacheWrite: 40, Requests: 2},
		{Day: today, Model: "ModelB", Input: 400, Output: 40, Requests: 4},
		{Day: today, Model: "modela", Input: 300, Output: 30, CacheRead: 50, CacheWrite: 60, Requests: 3},
	}
	if !reflect.DeepEqual(rows, wantRows) {
		t.Fatalf("DailyUsageRows mismatch:\ngot:  %+v\nwant: %+v", rows, wantRows)
	}

	empty, err := st.DailyUsageRows(id1, 0)
	if err != nil || len(empty) != 0 {
		t.Fatalf("DailyUsageRows(0): got %+v, %v", empty, err)
	}

	models, err := st.ObservedModels()
	if err != nil {
		t.Fatalf("ObservedModels: %v", err)
	}
	wantModels := []string{"alpha", "future-model", "modela", "ModelB", "old-model", "Zeta"}
	if !reflect.DeepEqual(models, wantModels) {
		t.Fatalf("ObservedModels mismatch:\ngot:  %v\nwant: %v", models, wantModels)
	}
}
