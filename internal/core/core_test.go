package core

import "testing"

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
