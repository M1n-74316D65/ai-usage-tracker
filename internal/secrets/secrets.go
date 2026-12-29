// Package secrets encrypts credentials at rest with AES-256-GCM.
package secrets

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

const (
	saltLen      = 16
	keyLen       = 32
	maxSaltCache = 64
)

var (
	kdfIterations = 600_000
	aut2Magic     = []byte("AUT2")
	errDecrypt    = errors.New("cannot decrypt credentials (wrong TRACKER_SECRET_KEY or secret.key?)")
)

type Box struct {
	aead   cipher.AEAD
	pass   string
	salt   []byte
	legacy cipher.AEAD
	mu     sync.Mutex
	bySalt map[[saltLen]byte]cipher.AEAD
}

// Load derives the key from TRACKER_SECRET_KEY via PBKDF2-SHA256 using
// <dataDir>/secret.salt if set (keeping a legacy raw SHA-256 fallback),
// otherwise it reads (or creates) <dataDir>/secret.key.
func Load(dataDir string) (*Box, error) {
	if pass := os.Getenv("TRACKER_SECRET_KEY"); pass != "" {
		salt, err := readOrCreateRandom(filepath.Join(dataDir, "secret.salt"), saltLen)
		if err != nil {
			return nil, err
		}
		key, err := pbkdf2.Key(sha256.New, pass, salt, kdfIterations, keyLen)
		if err != nil {
			return nil, err
		}
		aead, err := newGCM(key)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256([]byte(pass))
		legacy, err := newGCM(sum[:])
		if err != nil {
			return nil, err
		}
		return &Box{
			aead:   aead,
			pass:   pass,
			salt:   salt,
			legacy: legacy,
			bySalt: map[[saltLen]byte]cipher.AEAD{[saltLen]byte(salt): aead},
		}, nil
	}
	key, err := readOrCreateRandom(filepath.Join(dataDir, "secret.key"), keyLen)
	if err != nil {
		return nil, err
	}
	aead, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead}, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func readOrCreateRandom(path string, size int) ([]byte, error) {
	b, err := os.ReadFile(path)
	switch {
	case err == nil && len(b) == size:
		return b, nil
	case err == nil:
		return nil, fmt.Errorf("%s: expected %d bytes, got %d", path, size, len(b))
	case errors.Is(err, os.ErrNotExist):
		out := make([]byte, size)
		if _, err := rand.Read(out); err != nil {
			return nil, err
		}
		if err := writeFileAtomic(path, out, 0o600); err != nil {
			return nil, err
		}
		return out, nil
	default:
		return nil, err
	}
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			os.Remove(tmp)
		}
	}()
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func (b *Box) aeadForSalt(salt [saltLen]byte) (cipher.AEAD, error) {
	b.mu.Lock()
	aead, ok := b.bySalt[salt]
	b.mu.Unlock()
	if ok {
		return aead, nil
	}
	key, err := pbkdf2.Key(sha256.New, b.pass, salt[:], kdfIterations, keyLen)
	if err != nil {
		return nil, err
	}
	aead, err = newGCM(key)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if existing, ok := b.bySalt[salt]; ok {
		return existing, nil
	}
	if len(b.bySalt) >= maxSaltCache {
		primary := [saltLen]byte(b.salt)
		for k := range b.bySalt {
			if k != primary {
				delete(b.bySalt, k)
				break
			}
		}
	}
	b.bySalt[salt] = aead
	return aead, nil
}

func (b *Box) Seal(plain []byte) ([]byte, error) {
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	if b.salt != nil {
		out := make([]byte, 0, len(aut2Magic)+saltLen+len(nonce)+len(plain)+b.aead.Overhead())
		out = append(out, aut2Magic...)
		out = append(out, b.salt...)
		out = append(out, nonce...)
		return b.aead.Seal(out, nonce, plain, nil), nil
	}
	return b.aead.Seal(nonce, nonce, plain, nil), nil
}

func (b *Box) Open(sealed []byte) ([]byte, error) {
	plain, _, err := b.OpenWithStatus(sealed)
	return plain, err
}

// OpenWithStatus decrypts sealed and reports whether the legacy raw SHA-256
// passphrase derivation was used so callers can re-encrypt on startup.
func (b *Box) OpenWithStatus(sealed []byte) ([]byte, bool, error) {
	n := b.aead.NonceSize()
	if len(sealed) < n {
		return nil, false, errors.New("ciphertext too short")
	}
	if b.pass == "" {
		plain, err := b.aead.Open(nil, sealed[:n], sealed[n:], nil)
		if err != nil {
			return nil, false, errDecrypt
		}
		return plain, false, nil
	}
	hdr := len(aut2Magic) + saltLen
	if len(sealed) >= hdr+n && bytes.HasPrefix(sealed, aut2Magic) {
		var salt [saltLen]byte
		copy(salt[:], sealed[len(aut2Magic):hdr])
		aead, err := b.aeadForSalt(salt)
		if err != nil {
			return nil, false, err
		}
		if plain, err := aead.Open(nil, sealed[hdr:hdr+n], sealed[hdr+n:], nil); err == nil {
			return plain, false, nil
		}
	}
	if b.legacy != nil {
		if plain, err := b.legacy.Open(nil, sealed[:n], sealed[n:], nil); err == nil {
			return plain, true, nil
		}
	}
	return nil, false, errDecrypt
}
