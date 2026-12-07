// Package vault is the envelope encryption of the module (family-hub docs/CONTRACT.md, "Isolation and data").
//
// Every person who connects their account has a random 256-bit data key, kept only wrapped by the module's
// key-encryption key: the 32 bytes the hub mounts at $HUB_KEK_FILE. The data key seals, with AES-256-GCM, what the
// module keeps of that person: the MTProto session (it holds the auth key of their account) and their account's id
// and display name. A sealed value is a version byte, the 12-byte nonce, then the ciphertext with its tag. The
// associated data names the person and the field ("telegram/<account>/<person>/<field>"), so a value cannot be
// moved to another field, person or family unnoticed. Forgetting a person drops their wrapped key with the rest.
package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
)

// KeySize is the size of the KEK and of a data key.
const KeySize = 32

const (
	version   = 1
	nonceSize = 12
)

// ErrOpen is returned when a sealed value does not open: the wrong key, field or person, or tampering.
var ErrOpen = errors.New("vault: a sealed value does not open")

// LoadKEK reads the key-encryption key: 32 random bytes in base64 in the file the hub mounts. The error never
// holds the file's content.
func LoadKEK(path string) ([]byte, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // G304: the path is the deployer's $HUB_KEK_FILE
	if err != nil {
		return nil, fmt.Errorf("vault: the KEK file cannot be read: %w", errors.Unwrap(err))
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(key) != KeySize {
		return nil, errors.New("vault: the KEK must be 32 bytes in base64")
	}
	return key, nil
}

// NewDataKey returns a fresh random data key.
func NewDataKey() []byte {
	k := make([]byte, KeySize)
	_, _ = rand.Read(k) // crypto/rand.Read never fails
	return k
}

// Wrap seals a person's data key with the KEK.
func Wrap(kek, dataKey []byte, account, person string) ([]byte, error) {
	return seal(kek, dataKey, keyAAD(account, person))
}

// Unwrap opens a person's data key; ErrOpen when the KEK is not the one that wrapped it, or the key belongs to
// someone else.
func Unwrap(kek, wrapped []byte, account, person string) ([]byte, error) {
	k, err := open(kek, wrapped, keyAAD(account, person))
	if err != nil || len(k) != KeySize {
		return nil, ErrOpen
	}
	return k, nil
}

func keyAAD(account, person string) []byte { return []byte("telegram/key/" + account + "/" + person) }

// Box seals and opens values under one person's data key.
type Box struct {
	key             []byte
	account, person string
}

// NewBox returns the box of a person's data key.
func NewBox(dataKey []byte, account, person string) (*Box, error) {
	if len(dataKey) != KeySize {
		return nil, errors.New("vault: a data key is 32 bytes")
	}
	return &Box{key: dataKey, account: account, person: person}, nil
}

func (b *Box) aad(field string) []byte {
	return []byte("telegram/" + b.account + "/" + b.person + "/" + field)
}

// Seal seals plain for field (e.g. "session"). Nil or empty stays nil, so "no value" is still visible.
func (b *Box) Seal(plain []byte, field string) []byte {
	if len(plain) == 0 {
		return nil
	}
	out, err := seal(b.key, plain, b.aad(field))
	if err != nil {
		panic(err) // unreachable: the key size is checked in NewBox
	}
	return out
}

// Open opens a value Seal made for the same field; nil stays nil.
func (b *Box) Open(sealed []byte, field string) ([]byte, error) {
	if len(sealed) == 0 {
		return nil, nil
	}
	return open(b.key, sealed, b.aad(field))
}

func seal(key, plain, aad []byte) ([]byte, error) {
	g, err := gcm(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 1+nonceSize, 1+nonceSize+len(plain)+g.Overhead())
	out[0] = version
	_, _ = rand.Read(out[1:])
	return g.Seal(out, out[1:], plain, aad), nil
}

func open(key, sealed, aad []byte) ([]byte, error) {
	if len(sealed) < 1+nonceSize || sealed[0] != version {
		return nil, ErrOpen
	}
	g, err := gcm(key)
	if err != nil {
		return nil, err
	}
	p, err := g.Open(nil, sealed[1:1+nonceSize], sealed[1+nonceSize:], aad)
	if err != nil {
		return nil, ErrOpen
	}
	return p, nil
}

func gcm(key []byte) (cipher.AEAD, error) {
	if len(key) != KeySize {
		return nil, errors.New("vault: a key is 32 bytes")
	}
	c, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(c)
}
