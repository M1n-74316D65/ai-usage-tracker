package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"path/filepath"
	"testing"

	"github.com/Dukko/ai-usage-tracker/internal/secrets"
	"github.com/Dukko/ai-usage-tracker/internal/store"
)

func TestMigrateLegacySecrets(t *testing.T) {
	const pass = "test-passphrase-for-migration"
	t.Setenv("TRACKER_SECRET_KEY", pass)

	dir := t.TempDir()
	box, err := secrets.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "tracker.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	// Craft a legacy raw SHA-256 AES-GCM ciphertext.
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
	legacyPlain := []byte(`{"api_key":"legacy-secret"}`)
	legacySealed := gcm.Seal(nonce, nonce, legacyPlain, nil)

	modernPlain := []byte(`{"api_key":"modern-secret"}`)
	modernSealed, err := box.Seal(modernPlain)
	if err != nil {
		t.Fatal(err)
	}

	legacyID, err := st.CreateAccount("Legacy", "openai-api", legacySealed)
	if err != nil {
		t.Fatal(err)
	}
	emptyID, err := st.CreateAccount("Empty", "muse", []byte{})
	if err != nil {
		t.Fatal(err)
	}
	modernID, err := st.CreateAccount("Modern", "openrouter", modernSealed)
	if err != nil {
		t.Fatal(err)
	}

	migrateLegacySecrets(st, box)

	// Legacy secret must be upgraded to AUT2 and decrypt with legacy=false.
	gotLegacy, err := st.GetAccount(legacyID)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(gotLegacy.Secret, []byte("AUT2")) {
		t.Fatalf("legacy secret was not upgraded to AUT2 prefix")
	}
	plain, isLegacy, err := box.OpenWithStatus(gotLegacy.Secret)
	if err != nil || isLegacy || !bytes.Equal(plain, legacyPlain) {
		t.Fatalf("upgraded secret open = (%q, %v, %v), want (%q, false, nil)", plain, isLegacy, err, legacyPlain)
	}

	// Empty secret must remain empty.
	gotEmpty, err := st.GetAccount(emptyID)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotEmpty.Secret) != 0 {
		t.Fatalf("empty secret changed to %d bytes", len(gotEmpty.Secret))
	}

	// Non-legacy AUT2 secret must remain byte-for-byte untouched.
	gotModern, err := st.GetAccount(modernID)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotModern.Secret, modernSealed) {
		t.Fatalf("modern AUT2 secret was unexpectedly rewritten")
	}
}
