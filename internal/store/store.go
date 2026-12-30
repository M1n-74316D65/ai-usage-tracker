// Package store persists accounts and usage data in SQLite.
package store

import (
	"database/sql"
	"errors"
	"sync/atomic"
	"time"

	"github.com/Dukko/ai-usage-tracker/internal/core"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS accounts (
	id         INTEGER PRIMARY KEY,
	name       TEXT    NOT NULL,
	provider   TEXT    NOT NULL,
	secret     BLOB    NOT NULL,
	plan       TEXT    NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	last_poll  INTEGER NOT NULL DEFAULT 0,
	last_error TEXT    NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS daily_usage (
	account_id  INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	day         TEXT    NOT NULL,
	model       TEXT    NOT NULL,
	input       INTEGER NOT NULL DEFAULT 0,
	output      INTEGER NOT NULL DEFAULT 0,
	cache_read  INTEGER NOT NULL DEFAULT 0,
	cache_write INTEGER NOT NULL DEFAULT 0,
	requests    INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (account_id, day, model)
);
CREATE TABLE IF NOT EXISTS daily_cost (
	account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	day        TEXT    NOT NULL,
	usd        REAL    NOT NULL,
	PRIMARY KEY (account_id, day)
);
CREATE TABLE IF NOT EXISTS quota_snapshots (
	account_id   INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	ts           INTEGER NOT NULL,
	win          TEXT    NOT NULL,
	used_percent REAL    NOT NULL,
	resets_at    INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS quota_snapshots_idx ON quota_snapshots(account_id, win, ts);
CREATE TABLE IF NOT EXISTS muse_snapshots (
	account_id                   INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	recorded_at                  INTEGER NOT NULL,
	source                       TEXT    NOT NULL DEFAULT 'muse',
	plan                         TEXT    NOT NULL DEFAULT '',
	weekly_percent               REAL,
	weekly_resets_at             INTEGER,
	additional_percent           REAL,
	additional_tokens_remaining  INTEGER,
	received_at                  INTEGER NOT NULL,
	PRIMARY KEY (account_id, recorded_at)
);
CREATE TABLE IF NOT EXISTS model_prices (
	model       TEXT    NOT NULL,
	source      TEXT    NOT NULL,
	input       REAL    NOT NULL,
	output      REAL    NOT NULL,
	cache_read  REAL,
	cache_write REAL,
	updated_at  INTEGER NOT NULL,
	PRIMARY KEY (model, source)
);
`

type Store struct {
	db            *sql.DB
	retentionDays atomic.Int64 // how long quota history is kept
}

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", core.SQLiteURI(path, "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema + authSchema); err != nil {
		db.Close()
		return nil, err
	}
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	set, err := s.GetSettings()
	if err != nil {
		db.Close()
		return nil, err
	}
	s.retentionDays.Store(int64(set.RetentionDays))
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// migrate adds columns introduced after the first release.
func (s *Store) migrate() error {
	for _, m := range []struct{ table, column, ddl string }{
		{"accounts", "balance", `ALTER TABLE accounts ADD COLUMN balance REAL`},
		{"quota_snapshots", "detail", `ALTER TABLE quota_snapshots ADD COLUMN detail TEXT NOT NULL DEFAULT ''`},
	} {
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, m.table, m.column).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := s.db.Exec(m.ddl); err != nil {
				return err
			}
		}
	}
	if _, err := s.db.Exec(`DROP INDEX IF EXISTS muse_snapshots_idx`); err != nil {
		return err
	}
	return nil
}

type Account struct {
	ID        int64
	Name      string
	Provider  string
	Secret    []byte
	Plan      string
	CreatedAt int64
	LastPoll  int64
	LastError string
	Balance   *float64 // remaining prepaid credit in USD, nil if unknown
}

const accountCols = `id, name, provider, secret, plan, created_at, last_poll, last_error, balance`

func scanAccount(r interface{ Scan(...any) error }) (Account, error) {
	var a Account
	err := r.Scan(&a.ID, &a.Name, &a.Provider, &a.Secret, &a.Plan, &a.CreatedAt, &a.LastPoll, &a.LastError, &a.Balance)
	return a, err
}

func (s *Store) CreateAccount(name, provider string, secret []byte) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO accounts(name, provider, secret, created_at) VALUES (?, ?, ?, ?)`,
		name, provider, secret, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) ListAccounts() ([]Account, error) {
	rows, err := s.db.Query(`SELECT ` + accountCols + ` FROM accounts ORDER BY name COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) GetAccount(id int64) (Account, error) {
	return scanAccount(s.db.QueryRow(`SELECT `+accountCols+` FROM accounts WHERE id = ?`, id))
}

// FindAccountByProvider returns the first account fed by the given provider.
func (s *Store) FindAccountByProvider(provider string) (Account, error) {
	a, err := scanAccount(s.db.QueryRow(`SELECT `+accountCols+` FROM accounts WHERE provider = ? ORDER BY id LIMIT 1`, provider))
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	return a, err
}

func (s *Store) DeleteAccount(id int64) error {
	_, err := s.db.Exec(`DELETE FROM accounts WHERE id = ?`, id)
	return err
}

func (s *Store) RenameAccount(id int64, name string) error {
	_, err := s.db.Exec(`UPDATE accounts SET name = ? WHERE id = ?`, name, id)
	return err
}

func (s *Store) UpdateSecret(id int64, secret []byte) error {
	_, err := s.db.Exec(`UPDATE accounts SET secret = ? WHERE id = ?`, secret, id)
	return err
}

func (s *Store) RecordError(id int64, msg string) error {
	_, err := s.db.Exec(`UPDATE accounts SET last_poll = ?, last_error = ? WHERE id = ?`, time.Now().Unix(), msg, id)
	return err
}

// SaveResult stores one successful poll.
func (s *Store) SaveResult(id int64, r *core.Result) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().Unix()

	for _, u := range r.Usage {
		if _, err := tx.Exec(`INSERT INTO daily_usage(account_id, day, model, input, output, cache_read, cache_write, requests)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(account_id, day, model) DO UPDATE SET input=excluded.input, output=excluded.output,
				cache_read=excluded.cache_read, cache_write=excluded.cache_write, requests=excluded.requests`,
			id, u.Day, u.Model, u.Input, u.Output, u.CacheRead, u.CacheWrite, u.Requests); err != nil {
			return err
		}
	}
	for _, c := range r.Costs {
		if _, err := tx.Exec(`INSERT INTO daily_cost(account_id, day, usd) VALUES (?, ?, ?)
			ON CONFLICT(account_id, day) DO UPDATE SET usd=excluded.usd`, id, c.Day, c.USD); err != nil {
			return err
		}
	}
	for _, q := range r.Quotas {
		if _, err := tx.Exec(`INSERT INTO quota_snapshots(account_id, ts, win, used_percent, resets_at, detail) VALUES (?, ?, ?, ?, ?, ?)`,
			id, now, q.Window, q.UsedPercent, q.ResetsAt, q.Detail); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DELETE FROM quota_snapshots WHERE account_id = ? AND ts < ?`, id, now-s.retentionDays.Load()*86400); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE accounts SET last_poll = ?, last_error = '',
		plan = CASE WHEN ? != '' THEN ? WHEN ? THEN '' ELSE plan END,
		balance = COALESCE(?, balance) WHERE id = ?`,
		now, r.Plan, r.Plan, r.ClearPlan, r.Balance, id); err != nil {
		return err
	}
	return tx.Commit()
}

// ErrExpiredSnapshot is returned by SaveMuseSnapshot when recorded_at is older
// than the configured retention window.
var ErrExpiredSnapshot = errors.New("snapshot is older than retention window")

// SaveMuseSnapshot appends one Muse reading. Pushes are deduplicated on
// (account, recorded_at); a duplicate returns the reading stored earlier.
// The reading is also projected into quota_snapshots using the last known
// value of every field at or before recorded_at, so a partial push never
// hides a limit window or pulls future values backward.
func (s *Store) SaveMuseSnapshot(accountID int64, snap core.MuseSnapshot) (core.MuseSnapshot, bool, error) {
	if snap.Source == "" {
		snap.Source = "muse"
	}
	if snap.ReceivedAt == 0 {
		snap.ReceivedAt = time.Now().Unix()
	}
	cutoff := snap.ReceivedAt - s.retentionDays.Load()*86400
	if snap.RecordedAt < cutoff {
		return snap, false, ErrExpiredSnapshot
	}
	tx, err := s.db.Begin()
	if err != nil {
		return snap, false, err
	}
	defer tx.Rollback()

	prev, err := latestMuseValues(tx, accountID, snap.RecordedAt)
	if err != nil {
		return snap, false, err
	}
	res, err := tx.Exec(`INSERT INTO muse_snapshots(account_id, recorded_at, source, plan, weekly_percent,
		weekly_resets_at, additional_percent, additional_tokens_remaining, received_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(account_id, recorded_at) DO NOTHING`,
		accountID, snap.RecordedAt, snap.Source, snap.Plan, ptrValue(snap.WeeklyPercent), nullableInt(snap.WeeklyResetsAt),
		ptrValue(snap.AdditionalPercent), ptrValue(snap.AdditionalTokensRemaining), snap.ReceivedAt)
	if err != nil {
		return snap, false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return snap, false, err
	}
	if n == 0 {
		// Already stored (the pusher retried): return the original reading.
		got, err := museSnapshotAt(tx, accountID, snap.RecordedAt)
		if err != nil {
			return snap, false, err
		}
		if err := tx.Commit(); err != nil {
			return snap, false, err
		}
		return got, false, nil
	}

	merged := prev
	if snap.Plan != "" {
		merged.Plan = snap.Plan
	}
	if snap.WeeklyPercent != nil {
		merged.WeeklyPercent = snap.WeeklyPercent
	}
	if snap.WeeklyResetsAt != 0 {
		merged.WeeklyResetsAt = snap.WeeklyResetsAt
	}
	if snap.AdditionalPercent != nil {
		merged.AdditionalPercent = snap.AdditionalPercent
	}
	if snap.AdditionalTokensRemaining != nil {
		merged.AdditionalTokensRemaining = snap.AdditionalTokensRemaining
	}
	if merged.WeeklyPercent != nil {
		if _, err := tx.Exec(`INSERT INTO quota_snapshots(account_id, ts, win, used_percent, resets_at, detail)
			VALUES (?, ?, 'weekly', ?, ?, '')`,
			accountID, snap.RecordedAt, *merged.WeeklyPercent, merged.WeeklyResetsAt); err != nil {
			return snap, false, err
		}
	}
	if merged.AdditionalPercent != nil {
		detail := ""
		if merged.AdditionalTokensRemaining != nil {
			detail = "≈" + core.HumanTokens(*merged.AdditionalTokensRemaining) + " tokens left (approximate)"
		}
		if _, err := tx.Exec(`INSERT INTO quota_snapshots(account_id, ts, win, used_percent, resets_at, detail)
			VALUES (?, ?, 'additional tokens', ?, 0, ?)`,
			accountID, snap.RecordedAt, *merged.AdditionalPercent, detail); err != nil {
			return snap, false, err
		}
	}

	var maxRecordedAt int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(recorded_at), 0) FROM muse_snapshots WHERE account_id = ?`, accountID).Scan(&maxRecordedAt); err != nil {
		return snap, false, err
	}
	plan := ""
	if snap.Plan != "" && snap.RecordedAt >= maxRecordedAt {
		plan = snap.Plan
	}
	if _, err := tx.Exec(`UPDATE accounts SET last_poll = MAX(last_poll, ?), last_error = '',
		plan = CASE WHEN ? != '' THEN ? ELSE plan END WHERE id = ?`,
		snap.ReceivedAt, plan, plan, accountID); err != nil {
		return snap, false, err
	}

	if _, err := tx.Exec(`DELETE FROM muse_snapshots WHERE account_id = ? AND recorded_at < ?`, accountID, cutoff); err != nil {
		return snap, false, err
	}
	if _, err := tx.Exec(`DELETE FROM quota_snapshots WHERE account_id = ? AND ts < ?`, accountID, cutoff); err != nil {
		return snap, false, err
	}
	if err := tx.Commit(); err != nil {
		return snap, false, err
	}
	return snap, true, nil
}

func ptrValue[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullableInt(n int64) any {
	if n == 0 {
		return nil
	}
	return n
}

// latestMuseValues returns the last reported value of each Muse field at or
// before upTo, newest first, so pushes that omit a line keep the previous reading.
func latestMuseValues(tx *sql.Tx, accountID, upTo int64) (core.MuseSnapshot, error) {
	rows, err := tx.Query(`SELECT plan, weekly_percent, weekly_resets_at, additional_percent,
		additional_tokens_remaining FROM muse_snapshots WHERE account_id = ? AND recorded_at <= ? ORDER BY recorded_at DESC`, accountID, upTo)
	if err != nil {
		return core.MuseSnapshot{}, err
	}
	defer rows.Close()
	var out core.MuseSnapshot
	var plan, weekly, reset, add, tokens bool
	for rows.Next() {
		var p string
		var wp, ap sql.NullFloat64
		var wr, at sql.NullInt64
		if err := rows.Scan(&p, &wp, &wr, &ap, &at); err != nil {
			return out, err
		}
		if !plan && p != "" {
			out.Plan, plan = p, true
		}
		if !weekly && wp.Valid {
			v := wp.Float64
			out.WeeklyPercent, weekly = &v, true
		}
		if !reset && wr.Valid && wr.Int64 != 0 {
			out.WeeklyResetsAt, reset = wr.Int64, true
		}
		if !add && ap.Valid {
			v := ap.Float64
			out.AdditionalPercent, add = &v, true
		}
		if !tokens && at.Valid {
			v := at.Int64
			out.AdditionalTokensRemaining, tokens = &v, true
		}
		if plan && weekly && reset && add && tokens {
			break
		}
	}
	return out, rows.Err()
}

func museSnapshotAt(tx *sql.Tx, accountID, recordedAt int64) (core.MuseSnapshot, error) {
	var m core.MuseSnapshot
	var wp, ap sql.NullFloat64
	var wr, at sql.NullInt64
	err := tx.QueryRow(`SELECT source, recorded_at, plan, weekly_percent, weekly_resets_at,
		additional_percent, additional_tokens_remaining, received_at
		FROM muse_snapshots WHERE account_id = ? AND recorded_at = ?`, accountID, recordedAt).
		Scan(&m.Source, &m.RecordedAt, &m.Plan, &wp, &wr, &ap, &at, &m.ReceivedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	if err != nil {
		return m, err
	}
	if wp.Valid {
		m.WeeklyPercent = &wp.Float64
	}
	if wr.Valid {
		m.WeeklyResetsAt = wr.Int64
	}
	if ap.Valid {
		m.AdditionalPercent = &ap.Float64
	}
	if at.Valid {
		m.AdditionalTokensRemaining = &at.Int64
	}
	return m, nil
}

func (s *Store) LatestQuotas(id int64) ([]core.Quota, error) {
	// One row per window from the latest poll; MAX(rowid) makes SQLite take the
	// bare columns from the newest row if two polls landed in the same second.
	rows, err := s.db.Query(`SELECT win, used_percent, resets_at, detail, MAX(rowid) FROM quota_snapshots
		WHERE account_id = ? AND ts = (SELECT MAX(ts) FROM quota_snapshots WHERE account_id = ?)
		GROUP BY win ORDER BY win`, id, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Quota
	for rows.Next() {
		var q core.Quota
		var rowid int64
		if err := rows.Scan(&q.Window, &q.UsedPercent, &q.ResetsAt, &q.Detail, &rowid); err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

// QuotaSample is one recorded reading of a limit window.
type QuotaSample struct {
	TS          int64
	UsedPercent float64
	ResetsAt    int64
}

// QuotaHistory returns samples for one window since the given time, oldest first.
func (s *Store) QuotaHistory(id int64, window string, since time.Time) ([]QuotaSample, error) {
	rows, err := s.db.Query(`SELECT ts, used_percent, resets_at FROM quota_snapshots WHERE account_id = ? AND win = ? AND ts >= ? ORDER BY ts`,
		id, window, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QuotaSample
	for rows.Next() {
		var q QuotaSample
		if err := rows.Scan(&q.TS, &q.UsedPercent, &q.ResetsAt); err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

type DayTotal struct {
	Day                                            string
	USD                                            float64
	Input, Output, CacheRead, CacheWrite, Requests int64
}

func (d DayTotal) Tokens() int64 { return d.Input + d.Output + d.CacheRead + d.CacheWrite }

// DailyTotals returns one row per day for the last n days (oldest first), zero-filled.
func (s *Store) DailyTotals(id int64, days int) ([]DayTotal, error) {
	if days <= 0 {
		return nil, nil
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	start := today.AddDate(0, 0, -(days - 1))
	byDay := make(map[string]*DayTotal, days)
	out := make([]DayTotal, days)
	for i := range out {
		out[i].Day = start.AddDate(0, 0, i).Format(time.DateOnly)
		byDay[out[i].Day] = &out[i]
	}
	since := start.Format(time.DateOnly)

	rows, err := s.db.Query(`SELECT day, SUM(input), SUM(output), SUM(cache_read), SUM(cache_write), SUM(requests)
		FROM daily_usage WHERE account_id = ? AND day >= ? GROUP BY day`, id, since)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var d DayTotal
		if err := rows.Scan(&d.Day, &d.Input, &d.Output, &d.CacheRead, &d.CacheWrite, &d.Requests); err != nil {
			rows.Close()
			return nil, err
		}
		if t := byDay[d.Day]; t != nil {
			t.Input, t.Output, t.CacheRead, t.CacheWrite, t.Requests = d.Input, d.Output, d.CacheRead, d.CacheWrite, d.Requests
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = s.db.Query(`SELECT day, usd FROM daily_cost WHERE account_id = ? AND day >= ?`, id, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var day string
		var usd float64
		if err := rows.Scan(&day, &usd); err != nil {
			return nil, err
		}
		if t := byDay[day]; t != nil {
			t.USD = usd
		}
	}
	return out, rows.Err()
}

type ModelTotal struct {
	Model                                          string
	Input, Output, CacheRead, CacheWrite, Requests int64
}

func (m ModelTotal) Tokens() int64 { return m.Input + m.Output + m.CacheRead + m.CacheWrite }

func (s *Store) ModelTotals(id int64, days int) ([]ModelTotal, error) {
	if days <= 0 {
		return nil, nil
	}
	now := time.Now().UTC()
	since := now.AddDate(0, 0, -(days - 1)).Format(time.DateOnly)
	today := now.Format(time.DateOnly)
	rows, err := s.db.Query(`SELECT model, SUM(input), SUM(output), SUM(cache_read), SUM(cache_write), SUM(requests)
		FROM daily_usage WHERE account_id = ? AND day >= ? AND day <= ? GROUP BY model
		ORDER BY SUM(input + output + cache_read + cache_write) DESC`, id, since, today)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ModelTotal
	for rows.Next() {
		var m ModelTotal
		if err := rows.Scan(&m.Model, &m.Input, &m.Output, &m.CacheRead, &m.CacheWrite, &m.Requests); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// DailyUsageRows returns raw per-(day, model) usage rows for one account over the
// last days UTC days, ordered by day, model.
func (s *Store) DailyUsageRows(id int64, days int) ([]core.DailyUsage, error) {
	if days <= 0 {
		return nil, nil
	}
	now := time.Now().UTC()
	since := now.AddDate(0, 0, -(days - 1)).Format(time.DateOnly)
	today := now.Format(time.DateOnly)
	rows, err := s.db.Query(`SELECT day, model, input, output, cache_read, cache_write, requests
		FROM daily_usage WHERE account_id = ? AND day >= ? AND day <= ? ORDER BY day, model`, id, since, today)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.DailyUsage
	for rows.Next() {
		var u core.DailyUsage
		if err := rows.Scan(&u.Day, &u.Model, &u.Input, &u.Output, &u.CacheRead, &u.CacheWrite, &u.Requests); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// ObservedModels returns all distinct model names recorded across accounts,
// ordered case-insensitively.
func (s *Store) ObservedModels() ([]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT model FROM daily_usage ORDER BY model COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// AccountNavSummary holds lightweight per-account status and 30d totals for sidebar navigation.
type AccountNavSummary struct {
	ID          int64
	Name        string
	Provider    string
	LastError   string
	HasQuota    bool
	PeakQuota   float64
	CostRange   float64
	TokensRange int64
}

// AccountNavSummaries returns lightweight account summaries ordered by name COLLATE NOCASE.
func (s *Store) AccountNavSummaries(days int) ([]AccountNavSummary, error) {
	rows, err := s.db.Query(`SELECT id, name, provider, last_error FROM accounts ORDER BY name COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	var out []AccountNavSummary
	byID := map[int64]*AccountNavSummary{}
	for rows.Next() {
		var a AccountNavSummary
		if err := rows.Scan(&a.ID, &a.Name, &a.Provider, &a.LastError); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	for i := range out {
		byID[out[i].ID] = &out[i]
	}

	qRows, err := s.db.Query(`SELECT account_id, MAX(used_percent) FROM (
		SELECT q.account_id, q.win, q.used_percent, MAX(q.rowid)
		FROM quota_snapshots q
		JOIN (SELECT account_id, MAX(ts) AS max_ts FROM quota_snapshots GROUP BY account_id) m
			ON q.account_id = m.account_id AND q.ts = m.max_ts
		GROUP BY q.account_id, q.win
	) GROUP BY account_id`)
	if err != nil {
		return nil, err
	}
	for qRows.Next() {
		var id int64
		var peak float64
		if err := qRows.Scan(&id, &peak); err != nil {
			qRows.Close()
			return nil, err
		}
		if a := byID[id]; a != nil {
			a.HasQuota, a.PeakQuota = true, peak
		}
	}
	qRows.Close()
	if err := qRows.Err(); err != nil {
		return nil, err
	}

	if days <= 0 {
		return out, nil
	}
	now := time.Now().UTC()
	since := now.AddDate(0, 0, -(days - 1)).Format(time.DateOnly)
	today := now.Format(time.DateOnly)

	cRows, err := s.db.Query(`SELECT account_id, SUM(usd) FROM daily_cost WHERE day >= ? AND day <= ? GROUP BY account_id`, since, today)
	if err != nil {
		return nil, err
	}
	for cRows.Next() {
		var id int64
		var usd float64
		if err := cRows.Scan(&id, &usd); err != nil {
			cRows.Close()
			return nil, err
		}
		if a := byID[id]; a != nil {
			a.CostRange = usd
		}
	}
	cRows.Close()
	if err := cRows.Err(); err != nil {
		return nil, err
	}

	uRows, err := s.db.Query(`SELECT account_id, SUM(input + output + cache_read + cache_write)
		FROM daily_usage WHERE day >= ? AND day <= ? GROUP BY account_id`, since, today)
	if err != nil {
		return nil, err
	}
	for uRows.Next() {
		var id, tok int64
		if err := uRows.Scan(&id, &tok); err != nil {
			uRows.Close()
			return nil, err
		}
		if a := byID[id]; a != nil {
			a.TokensRange = tok
		}
	}
	uRows.Close()
	return out, uRows.Err()
}
