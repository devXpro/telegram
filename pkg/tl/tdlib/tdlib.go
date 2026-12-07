// Package tdlib embeds TDLib's Telegram API schema (telegram_api.tl, layer 234) and parses it once for package tl.
//
// The file is copied byte for byte from TDLib (Boost Software License 1.0, see NOTICE and LICENSE_1_0.txt) and
// pinned by its sha256: the pin is checked before the schema is parsed. A layer bump replaces the file, Layer,
// Commit and SHA256 together, and then the golden, round-trip and differential tests run again.
package tdlib

import (
	"crypto/sha256"
	_ "embed" // the schema text
	"encoding/hex"
	"fmt"
	"sync"

	"github.com/devXpro/telegram/pkg/tl"
)

// Layer is the API layer of the schema: MTPROTO_LAYER in td/telegram/Version.h at Commit.
const Layer = 234

// Commit is the TDLib commit the schema is copied from (td/generate/scheme/telegram_api.tl).
const Commit = "5d2c992b045cbe2cb17116b64d7dad36cadce16e"

// SHA256 is the sha256 of the embedded telegram_api.tl.
const SHA256 = "d0fac4a5a2e2a4ace78dafaed2416179db54362671dddefa370429e41cce69d5"

//go:embed telegram_api.tl
var source []byte

// Source returns a copy of the embedded schema text.
func Source() []byte { return append([]byte(nil), source...) }

var (
	once    sync.Once
	schema  *tl.Schema
	errLoad error
)

// Load returns the parsed schema, parsed once after the sha256 pin is checked.
func Load() (*tl.Schema, error) {
	once.Do(func() {
		sum := sha256.Sum256(source)
		if got := hex.EncodeToString(sum[:]); got != SHA256 {
			errLoad = fmt.Errorf("tdlib: telegram_api.tl has the sha256 %s, not the pinned %s", got, SHA256)
			return
		}
		schema, errLoad = tl.Parse(source)
	})
	return schema, errLoad
}

// Schema returns the parsed schema. It panics if the embedded schema does not load, which its tests rule out.
func Schema() *tl.Schema {
	s, err := Load()
	if err != nil {
		panic(err)
	}
	return s
}
