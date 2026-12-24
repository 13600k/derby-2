package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Box encrypts small values with keys derived from the master key.
type Box struct {
	master []byte
	aead   cipher.AEAD
}

func NewBox(master []byte) (*Box, error) {
	if len(master) < 32 {
		return nil, errors.New("the master key must be at least 32 bytes")
	}
	b := &Box{master: master}
	k := b.Derive("storage")
	block, err := aes.NewCipher(k[:])
	if err != nil {
		return nil, err
	}
	b.aead, err = cipher.NewGCM(block)
	return b, err
}

// Derive returns an independent key for one purpose.
func (b *Box) Derive(purpose string) (k [32]byte) {
	out, err := hkdf.Key(sha256.New, b.master, nil, "derby2 "+purpose, 32)
	if err != nil {
		panic(err)
	}
	copy(k[:], out)
	return k
}

// Seal encrypts plain. label ties the result to its place, so a value copied
// to another row does not open.
func (b *Box) Seal(label string, plain []byte) []byte {
	nonce := make([]byte, b.aead.NonceSize())
	rand.Read(nonce)
	return b.aead.Seal(nonce, nonce, plain, []byte(label))
}

func (b *Box) Open(label string, sealed []byte) ([]byte, error) {
	n := b.aead.NonceSize()
	if len(sealed) < n {
		return nil, errors.New("encrypted value is too short")
	}
	return b.aead.Open(nil, sealed[:n], sealed[n:], []byte(label))
}

// MasterKey reads the key file, creating it on first start.
func MasterKey(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		key := make([]byte, 32)
		rand.Read(key)
		return key, os.WriteFile(path, []byte(base64.StdEncoding.EncodeToString(key)+"\n"), 0o600)
	}
	if err != nil {
		return nil, err
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(key) < 32 {
		return nil, fmt.Errorf("%s does not hold a master key: expected at least 32 bytes in base64", path)
	}
	return key, nil
}

// Hint shows just enough of a secret to recognise it.
func Hint(secret string) string {
	if len(secret) < 12 {
		return "set"
	}
	return "…" + secret[len(secret)-4:]
}
