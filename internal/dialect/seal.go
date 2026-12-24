package dialect

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
)

// Origin says which member produced a piece of reasoning. Endpoint stands for
// the account too, since each endpoint has one credential.
type Origin struct {
	Format   Format `json:"f"`
	Endpoint string `json:"e"`
	Model    string `json:"m"`
}

// SealedReasoning is what travels inside a sealed token.
type SealedReasoning struct {
	Origin   Origin `json:"o"`
	Text     string `json:"t,omitzero"`
	Token    string `json:"s,omitzero"`
	Redacted bool   `json:"r,omitzero"`
}

// Sealer wraps a member's reasoning so that an agent speaking another format can
// carry it, and so that it is only ever returned to the member that wrote it.
type Sealer struct {
	aead     cipher.AEAD
	nonceKey []byte
}

const sealPrefix = "d2r1_"

func NewSealer(key [32]byte) *Sealer {
	sub := func(label string) []byte {
		h := hmac.New(sha256.New, key[:])
		h.Write([]byte(label))
		return h.Sum(nil)
	}
	block, err := aes.NewCipher(sub("reasoning"))
	if err != nil {
		panic(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return &Sealer{aead: aead, nonceKey: sub("nonce")}
}

// Sealed reports whether an opaque token was made by a Sealer.
func Sealed(s string) bool { return strings.HasPrefix(s, sealPrefix) }

// Seal gives the same token for the same reasoning, so replays stay cacheable.
func (s *Sealer) Seal(r SealedReasoning) string {
	plain := marshal(r)
	h := hmac.New(sha256.New, s.nonceKey)
	h.Write(plain)
	nonce := h.Sum(nil)[:s.aead.NonceSize()]
	return sealPrefix + base64.RawURLEncoding.EncodeToString(s.aead.Seal(nonce, nonce, plain, nil))
}

var errSeal = errors.New("reasoning token is not valid")

func (s *Sealer) Open(token string) (SealedReasoning, error) {
	var out SealedReasoning
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(token, sealPrefix))
	if err != nil || !Sealed(token) || len(raw) < s.aead.NonceSize() {
		return out, errSeal
	}
	n := s.aead.NonceSize()
	plain, err := s.aead.Open(nil, raw[:n], raw[n:], nil)
	if err != nil || unmarshal(plain, &out) != nil {
		return SealedReasoning{}, errSeal
	}
	return out, nil
}
