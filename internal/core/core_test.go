package core

import (
	"math"
	"testing"
)

func TestSQLiteURI(t *testing.T) {
	for _, tc := range []struct {
		name, path, query, want string
	}{
		{
			name:  "relative path",
			path:  "data/tracker.db",
			query: "mode=ro",
			want:  "file:data/tracker.db?mode=ro",
		},
		{
			name:  "unix path with special chars",
			path:  "/tmp/a#b?c 100%/t.db",
			query: "mode=ro",
			want:  "file:///tmp/a%23b%3Fc%20100%25/t.db?mode=ro",
		},
		{
			name:  "windows drive path",
			path:  `C:\Users\me\a#1\opencode.db`,
			query: "mode=ro",
			want:  "file:///C:/Users/me/a%231/opencode.db?mode=ro",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := SQLiteURI(tc.path, tc.query); got != tc.want {
				t.Errorf("SQLiteURI(%q, %q) = %q, want %q", tc.path, tc.query, got, tc.want)
			}
		})
	}
}

func TestModelPriceCostUSD(t *testing.T) {
	cr, cw := 0.30, 3.75
	zero := 0.0
	tests := []struct {
		name                            string
		price                           ModelPrice
		input, output, cacheRd, cacheWr int64
		want                            float64
	}{
		{
			name:  "explicit cache rates (Sonnet-like)",
			price: ModelPrice{Model: "claude-sonnet-4-5", Input: 3.0, Output: 15.0, CacheRead: &cr, CacheWrite: &cw},
			input: 1_000_000, output: 500_000, cacheRd: 2_000_000, cacheWr: 400_000,
			want: 3.0 + 7.5 + 0.6 + 1.5, // 12.60
		},
		{
			name:  "nil cache rates fall back to input rate",
			price: ModelPrice{Model: "gpt-4o", Input: 2.5, Output: 10.0},
			input: 1_000_000, output: 1_000_000, cacheRd: 1_000_000, cacheWr: 1_000_000,
			want: 2.5 + 10.0 + 2.5 + 2.5, // 17.50
		},
		{
			name:  "explicit zero cache read honored instead of falling back",
			price: ModelPrice{Model: "free-cache", Input: 4.0, Output: 12.0, CacheRead: &zero, CacheWrite: &zero},
			input: 500_000, output: 250_000, cacheRd: 10_000_000, cacheWr: 5_000_000,
			want: 2.0 + 3.0, // 5.00
		},
		{
			name:  "negative token counts clamped to zero",
			price: ModelPrice{Model: "m", Input: 3.0, Output: 15.0},
			input: -100, output: 1_000_000, cacheRd: -50, cacheWr: -10,
			want: 15.0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.price.CostUSD(tc.input, tc.output, tc.cacheRd, tc.cacheWr)
			if math.Abs(got-tc.want) > 1e-9 {
				t.Fatalf("CostUSD() = %v, want %v", got, tc.want)
			}
		})
	}
}
