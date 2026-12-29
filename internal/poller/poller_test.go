package poller

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dukko/ai-usage-tracker/internal/core"
	"github.com/Dukko/ai-usage-tracker/internal/providers"
	"github.com/Dukko/ai-usage-tracker/internal/secrets"
	"github.com/Dukko/ai-usage-tracker/internal/store"
)

type stubProvider struct {
	id    string
	kind  string
	fetch func(ctx context.Context, creds *core.Credentials) (*core.Result, error)
}

func (s stubProvider) ID() string    { return s.id }
func (s stubProvider) Label() string { return s.id }
func (s stubProvider) Kind() string {
	if s.kind != "" {
		return s.kind
	}
	return providers.KindOAuth
}
func (s stubProvider) Fetch(ctx context.Context, creds *core.Credentials) (*core.Result, error) {
	return s.fetch(ctx, creds)
}

func newTestEnv(t *testing.T) (*Poller, *store.Store, *secrets.Box, map[string]providers.Provider) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "tracker.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	box, err := secrets.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	stubs := map[string]providers.Provider{}
	p := New(st, box, time.Hour)
	p.getProvider = func(id string) (providers.Provider, bool) {
		prov, ok := stubs[id]
		return prov, ok
	}
	return p, st, box, stubs
}

func createTestAccount(t *testing.T, st *store.Store, box *secrets.Box, name, provID string, creds core.Credentials) int64 {
	t.Helper()
	raw, err := json.Marshal(creds)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := box.Seal(raw)
	if err != nil {
		t.Fatal(err)
	}
	id, err := st.CreateAccount(name, provID, sealed)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestPollPerAccountConcurrency(t *testing.T) {
	p, st, box, stubs := newTestEnv(t)

	enteredA := make(chan struct{})
	releaseA := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(releaseA) })

	stubs["stub-a"] = stubProvider{
		id: "stub-a",
		fetch: func(ctx context.Context, creds *core.Credentials) (*core.Result, error) {
			close(enteredA)
			select {
			case <-releaseA:
				return &core.Result{Plan: "plan-a"}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}
	stubs["stub-b"] = stubProvider{
		id: "stub-b",
		fetch: func(ctx context.Context, creds *core.Credentials) (*core.Result, error) {
			return &core.Result{Plan: "plan-b"}, nil
		},
	}

	idA := createTestAccount(t, st, box, "Account A", "stub-a", core.Credentials{AccessToken: "a"})
	idB := createTestAccount(t, st, box, "Account B", "stub-b", core.Credentials{AccessToken: "b"})

	doneA := make(chan error, 1)
	go func() {
		doneA <- p.Poll(context.Background(), idA)
	}()

	select {
	case <-enteredA:
	case <-time.After(2 * time.Second):
		t.Fatal("account A never entered Fetch")
	}

	doneB := make(chan error, 1)
	go func() {
		doneB <- p.Poll(context.Background(), idB)
	}()

	select {
	case err := <-doneB:
		if err != nil {
			t.Fatalf("account B failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("account B blocked waiting for account A")
	}

	releaseOnce.Do(func() { close(releaseA) })
	select {
	case err := <-doneA:
		if err != nil {
			t.Fatalf("account A failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("account A did not finish after release")
	}

	a, err := st.GetAccount(idA)
	if err != nil || a.Plan != "plan-a" {
		t.Fatalf("account A = %+v, err=%v", a, err)
	}
	b, err := st.GetAccount(idB)
	if err != nil || b.Plan != "plan-b" {
		t.Fatalf("account B = %+v, err=%v", b, err)
	}
}

func TestPollSameAccountSerializes(t *testing.T) {
	p, st, box, stubs := newTestEnv(t)

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	stubs["stub-serial"] = stubProvider{
		id: "stub-serial",
		fetch: func(ctx context.Context, creds *core.Credentials) (*core.Result, error) {
			n := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if n <= prev || maxInFlight.CompareAndSwap(prev, n) {
					break
				}
			}
			time.Sleep(50 * time.Millisecond)
			inFlight.Add(-1)
			return &core.Result{}, nil
		},
	}

	id := createTestAccount(t, st, box, "Serial", "stub-serial", core.Credentials{AccessToken: "tok"})

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- p.Poll(context.Background(), id)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("poll failed: %v", err)
		}
	}
	if maxInFlight.Load() != 1 {
		t.Fatalf("expected serialized polls (max 1 in flight), got %d", maxInFlight.Load())
	}
}

func TestPollPersistsRotatedTokenOnFetchError(t *testing.T) {
	p, st, box, stubs := newTestEnv(t)

	wantErr := errors.New("upstream 500")
	stubs["stub-rotate"] = stubProvider{
		id: "stub-rotate",
		fetch: func(ctx context.Context, creds *core.Credentials) (*core.Result, error) {
			creds.RefreshToken = "new-ref"
			return nil, wantErr
		},
	}

	id := createTestAccount(t, st, box, "Rotate", "stub-rotate", core.Credentials{
		AccessToken:  "old-acc",
		RefreshToken: "old-ref",
	})

	err := p.Poll(context.Background(), id)
	if !errors.Is(err, wantErr) {
		t.Fatalf("got err=%v, want %v", err, wantErr)
	}

	a, err := st.GetAccount(id)
	if err != nil {
		t.Fatal(err)
	}
	if a.LastError != wantErr.Error() {
		t.Fatalf("last_error = %q, want %q", a.LastError, wantErr.Error())
	}
	plain, err := box.Open(a.Secret)
	if err != nil {
		t.Fatal(err)
	}
	var got core.Credentials
	if err := json.Unmarshal(plain, &got); err != nil {
		t.Fatal(err)
	}
	if got.RefreshToken != "new-ref" {
		t.Fatalf("refresh_token = %q, want %q", got.RefreshToken, "new-ref")
	}
}

func TestPollCanceledContextBeforeLockDoesNotRecordError(t *testing.T) {
	p, st, box, stubs := newTestEnv(t)

	var calls atomic.Int32
	stubs["stub-cancel"] = stubProvider{
		id: "stub-cancel",
		fetch: func(ctx context.Context, creds *core.Credentials) (*core.Result, error) {
			calls.Add(1)
			return &core.Result{}, nil
		},
	}

	id := createTestAccount(t, st, box, "Cancel", "stub-cancel", core.Credentials{AccessToken: "tok"})

	lock := p.lockFor(id)
	lock.Lock()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan error, 1)
	go func() {
		done <- p.Poll(ctx, id)
	}()

	time.Sleep(20 * time.Millisecond)
	lock.Unlock()

	err := <-done
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got err=%v, want context.Canceled", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("fetch should not have been called, got %d calls", calls.Load())
	}
	a, err := st.GetAccount(id)
	if err != nil {
		t.Fatal(err)
	}
	if a.LastError != "" {
		t.Fatalf("last_error = %q, want empty", a.LastError)
	}
}

func TestTriggerPollAllCoalesces(t *testing.T) {
	p, st, box, stubs := newTestEnv(t)

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	var calls atomic.Int32

	stubs["stub-sweep"] = stubProvider{
		id: "stub-sweep",
		fetch: func(ctx context.Context, creds *core.Credentials) (*core.Result, error) {
			if calls.Add(1) == 1 {
				close(entered)
			}
			select {
			case <-release:
				return &core.Result{}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}

	createTestAccount(t, st, box, "Sweep", "stub-sweep", core.Credentials{AccessToken: "tok"})

	if !p.TriggerPollAll(context.Background()) {
		t.Fatal("first TriggerPollAll should return true")
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("sweep never started")
	}
	if p.TriggerPollAll(context.Background()) {
		t.Fatal("second TriggerPollAll while sweeping should return false")
	}

	releaseOnce.Do(func() { close(release) })

	deadline := time.Now().Add(2 * time.Second)
	for p.sweeping.Load() {
		if time.Now().After(deadline) {
			t.Fatal("sweep did not clear sweeping flag")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 fetch call, got %d", calls.Load())
	}
}
