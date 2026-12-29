package secrets

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func fastKDF(t *testing.T) {
	t.Helper()
	prev := kdfIterations
	kdfIterations = 1000
	t.Cleanup(func() { kdfIterations = prev })
}

func sealLegacy(t *testing.T, pass string, plain []byte) []byte {
	t.Helper()
	sum := sha256.Sum256([]byte(pass))
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	return gcm.Seal(nonce, nonce, plain, nil)
}

func TestDefaultKDFIterations(t *testing.T) {
	if kdfIterations != 600_000 {
		t.Fatalf("kdfIterations = %d, want 600000", kdfIterations)
	}
}

func TestKeyFileRoundTripAndTamper(t *testing.T) {
	t.Setenv("TRACKER_SECRET_KEY", "")
	dir := t.TempDir()

	box1, err := Load(dir)
	if err != nil {
		t.Fatalf("Load(dir): %v", err)
	}
	keyPath := filepath.Join(dir, "secret.key")
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat secret.key: %v", err)
	}
	if info.Size() != 32 {
		t.Fatalf("secret.key size = %d, want 32", info.Size())
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("secret.key perm = %o, want 0600", perm)
	}
	if _, err := os.Stat(filepath.Join(dir, "secret.salt")); !os.IsNotExist(err) {
		t.Fatalf("expected no secret.salt in key-file mode, err = %v", err)
	}

	plain := []byte("sk-ant-test-secret-value")
	sealed, err := box1.Seal(plain)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}

	box2, err := Load(dir)
	if err != nil {
		t.Fatalf("reload Load(dir): %v", err)
	}
	got, legacy, err := box2.OpenWithStatus(sealed)
	if err != nil {
		t.Fatalf("OpenWithStatus: %v", err)
	}
	if legacy {
		t.Fatalf("legacy = true, want false")
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("got %q, want %q", got, plain)
	}

	// Truncated ciphertext.
	if _, err := box2.Open(sealed[:4]); err == nil {
		t.Fatalf("expected error on truncated ciphertext")
	}

	// Flipped byte.
	flipped := append([]byte(nil), sealed...)
	flipped[len(flipped)-1] ^= 0xff
	if _, err := box2.Open(flipped); err == nil {
		t.Fatalf("expected error on flipped ciphertext byte")
	}

	// Wrong key.
	wrongBox, err := Load(t.TempDir())
	if err != nil {
		t.Fatalf("Load(wrong): %v", err)
	}
	if _, err := wrongBox.Open(sealed); err == nil {
		t.Fatalf("expected error with wrong key")
	}
}

func TestPassphrasePBKDF2AndLegacyFallback(t *testing.T) {
	fastKDF(t)
	const pass = "my passphrase"
	t.Setenv("TRACKER_SECRET_KEY", pass)
	dir := t.TempDir()

	box, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	saltPath := filepath.Join(dir, "secret.salt")
	info, err := os.Stat(saltPath)
	if err != nil {
		t.Fatalf("stat secret.salt: %v", err)
	}
	if info.Size() != 16 {
		t.Fatalf("secret.salt size = %d, want 16", info.Size())
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("secret.salt perm = %o, want 0600", perm)
	}
	salt1, err := os.ReadFile(saltPath)
	if err != nil {
		t.Fatalf("read secret.salt: %v", err)
	}

	plain := []byte("oauth-refresh-token-123")
	sealed, err := box.Seal(plain)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if !bytes.HasPrefix(sealed, []byte("AUT2")) {
		t.Fatalf("sealed ciphertext missing AUT2 prefix: %q", sealed[:min(4, len(sealed))])
	}
	if !bytes.Equal(sealed[4:20], salt1) {
		t.Fatalf("AUT2 embedded salt does not match secret.salt")
	}

	got, legacy, err := box.OpenWithStatus(sealed)
	if err != nil {
		t.Fatalf("OpenWithStatus(AUT2): %v", err)
	}
	if legacy {
		t.Fatalf("AUT2 legacy = true, want false")
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("AUT2 got %q, want %q", got, plain)
	}

	// Reload reuses the same salt file.
	reloaded, err := Load(dir)
	if err != nil {
		t.Fatalf("reload Load: %v", err)
	}
	salt2, err := os.ReadFile(saltPath)
	if err != nil {
		t.Fatalf("re-read secret.salt: %v", err)
	}
	if !bytes.Equal(salt1, salt2) {
		t.Fatalf("secret.salt changed across reload")
	}
	if got, err := reloaded.Open(sealed); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("reloaded Open = (%q, %v), want (%q, nil)", got, err, plain)
	}

	// Legacy raw SHA-256 ciphertext fallback.
	legacyBlob := sealLegacy(t, pass, plain)
	gotLegacy, err := box.Open(legacyBlob)
	if err != nil {
		t.Fatalf("Open(legacy): %v", err)
	}
	if !bytes.Equal(gotLegacy, plain) {
		t.Fatalf("Open(legacy) got %q, want %q", gotLegacy, plain)
	}
	gotLegacy, wasLegacy, err := box.OpenWithStatus(legacyBlob)
	if err != nil {
		t.Fatalf("OpenWithStatus(legacy): %v", err)
	}
	if !wasLegacy {
		t.Fatalf("OpenWithStatus(legacy) legacy = false, want true")
	}
	if !bytes.Equal(gotLegacy, plain) {
		t.Fatalf("OpenWithStatus(legacy) got %q, want %q", gotLegacy, plain)
	}

	// Flipped byte fails.
	flipped := append([]byte(nil), sealed...)
	flipped[len(flipped)-1] ^= 0x01
	if _, _, err := box.OpenWithStatus(flipped); err == nil {
		t.Fatalf("expected error on flipped AUT2 byte")
	}

	// Wrong passphrase fails both AUT2 and legacy ciphertexts.
	t.Setenv("TRACKER_SECRET_KEY", "wrong passphrase")
	wrongBox, err := Load(dir)
	if err != nil {
		t.Fatalf("Load(wrong passphrase): %v", err)
	}
	if _, err := wrongBox.Open(sealed); err == nil {
		t.Fatalf("expected wrong passphrase to fail AUT2 Open")
	}
	if _, _, err := wrongBox.OpenWithStatus(sealed); err == nil {
		t.Fatalf("expected wrong passphrase to fail AUT2 OpenWithStatus")
	}
	if _, err := wrongBox.Open(legacyBlob); err == nil {
		t.Fatalf("expected wrong passphrase to fail legacy Open")
	}
	if _, _, err := wrongBox.OpenWithStatus(legacyBlob); err == nil {
		t.Fatalf("expected wrong passphrase to fail legacy OpenWithStatus")
	}
}

func TestPassphraseDecryptWithoutSaltFile(t *testing.T) {
	fastKDF(t)
	t.Setenv("TRACKER_SECRET_KEY", "restore-passphrase")

	dir1 := t.TempDir()
	box1, err := Load(dir1)
	if err != nil {
		t.Fatalf("Load(dir1): %v", err)
	}
	plain := []byte("restored-api-key")
	sealed, err := box1.Seal(plain)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}

	// Fresh host/dir with no matching secret.salt.
	dir2 := t.TempDir()
	box2, err := Load(dir2)
	if err != nil {
		t.Fatalf("Load(dir2): %v", err)
	}
	s1, err := os.ReadFile(filepath.Join(dir1, "secret.salt"))
	if err != nil {
		t.Fatalf("read dir1 salt: %v", err)
	}
	s2, err := os.ReadFile(filepath.Join(dir2, "secret.salt"))
	if err != nil {
		t.Fatalf("read dir2 salt: %v", err)
	}
	if bytes.Equal(s1, s2) {
		t.Fatalf("expected dir2 to generate a distinct secret.salt")
	}

	got, legacy, err := box2.OpenWithStatus(sealed)
	if err != nil {
		t.Fatalf("box2.OpenWithStatus(sealed): %v", err)
	}
	if legacy {
		t.Fatalf("legacy = true, want false")
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("box2 got %q, want %q", got, plain)
	}
}

func TestInvalidSaltLengthRejected(t *testing.T) {
	fastKDF(t)
	t.Setenv("TRACKER_SECRET_KEY", "some-pass")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "secret.salt"), []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir); err == nil {
		t.Fatalf("expected error for invalid secret.salt length")
	}
}

func TestSaltCacheBoundedAndConcurrent(t *testing.T) {
	fastKDF(t)
	t.Setenv("TRACKER_SECRET_KEY", "cache-pass")
	reader, err := Load(t.TempDir())
	if err != nil {
		t.Fatalf("Load(reader): %v", err)
	}

	const n = 75
	blobs := make([][]byte, n)
	for i := range n {
		b, err := Load(t.TempDir())
		if err != nil {
			t.Fatalf("Load(%d): %v", i, err)
		}
		blobs[i], err = b.Seal([]byte("payload"))
		if err != nil {
			t.Fatalf("Seal(%d): %v", i, err)
		}
	}

	var wg sync.WaitGroup
	errs := make(chan error, n)
	for _, blob := range blobs {
		wg.Add(1)
		go func(ct []byte) {
			defer wg.Done()
			plain, legacy, err := reader.OpenWithStatus(ct)
			if err != nil {
				errs <- err
				return
			}
			if legacy || string(plain) != "payload" {
				errs <- os.ErrInvalid
			}
		}(blob)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent OpenWithStatus failed: %v", err)
	}

	reader.mu.Lock()
	cacheLen := len(reader.bySalt)
	reader.mu.Unlock()
	if cacheLen > 64 {
		t.Fatalf("bySalt cache size = %d, want <= 64", cacheLen)
	}
}
