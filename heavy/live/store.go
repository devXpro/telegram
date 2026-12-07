package live

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/devXpro/telegram/pkg/tglite"
)

// The files the harness keeps in its scratch directory; clean refuses a directory with anything else in it.
const (
	sessionA     = "session-a.json"
	sessionB     = "session-b.json"
	passwordFile = "a.password"
)

// fileStore is a tglite.SessionStore in one file of the scratch directory (0600). It holds the test accounts' auth
// keys: never print it.
type fileStore struct {
	path string
}

// Load implements tglite.SessionStore.
func (s fileStore) Load(context.Context) (tglite.Session, error) {
	b, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return tglite.Session{}, tglite.ErrNoSession
	}
	if err != nil {
		return tglite.Session{}, err
	}
	var sess tglite.Session
	if err := json.Unmarshal(b, &sess); err != nil {
		return tglite.Session{}, fmt.Errorf("live: the session file is damaged: %w", errors.Unwrap(err))
	}
	return sess, nil
}

// Save implements tglite.SessionStore.
func (s fileStore) Save(_ context.Context, sess tglite.Session) error {
	b, err := json.Marshal(sess)
	if err != nil {
		return err
	}
	return writeSecret(s.path, b)
}

// remove drops the stored session.
func (s fileStore) remove() error {
	err := os.Remove(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// writeSecret writes b to path (0600) through a temporary file in the same directory.
func writeSecret(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// cleanDir removes the scratch directory, but only when it holds nothing but the harness's own files.
func cleanDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	own := []string{sessionA, sessionB, passwordFile}
	for _, e := range entries {
		if !slices.Contains(own, e.Name()) || !e.Type().IsRegular() {
			return refuse("the scratch directory holds files the harness did not write; not removed")
		}
	}
	for _, e := range entries {
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return os.Remove(dir)
}
