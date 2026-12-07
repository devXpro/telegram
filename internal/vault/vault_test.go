package vault

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWrapAndBox(t *testing.T) {
	kek := NewDataKey()
	dk := NewDataKey()
	w, err := Wrap(kek, dk, "acc_a", "per_1")
	require.NoError(t, err)
	assert.False(t, bytes.Contains(w, dk))

	got, err := Unwrap(kek, w, "acc_a", "per_1")
	require.NoError(t, err)
	assert.Equal(t, dk, got)
	_, err = Unwrap(kek, w, "acc_b", "per_1")
	require.ErrorIs(t, err, ErrOpen, "a key wrapped for one account does not open for another")
	_, err = Unwrap(kek, w, "acc_a", "per_2")
	require.ErrorIs(t, err, ErrOpen, "a key wrapped for one person does not open for another")
	_, err = Unwrap(NewDataKey(), w, "acc_a", "per_1")
	require.ErrorIs(t, err, ErrOpen)

	box, err := NewBox(dk, "acc_a", "per_1")
	require.NoError(t, err)
	s := box.Seal([]byte(`{"AuthKey":"secret-session"}`), "session")
	assert.NotContains(t, string(s), "secret-session")
	p, err := box.Open(s, "session")
	require.NoError(t, err)
	assert.JSONEq(t, `{"AuthKey":"secret-session"}`, string(p))

	_, err = box.Open(s, "self")
	require.ErrorIs(t, err, ErrOpen, "another field")
	other, err := NewBox(dk, "acc_a", "per_2")
	require.NoError(t, err)
	_, err = other.Open(s, "session")
	require.ErrorIs(t, err, ErrOpen, "another person")
	family, err := NewBox(dk, "acc_b", "per_1")
	require.NoError(t, err)
	_, err = family.Open(s, "session")
	require.ErrorIs(t, err, ErrOpen, "another account")
	s[len(s)-1] ^= 1
	_, err = box.Open(s, "session")
	require.ErrorIs(t, err, ErrOpen, "tampered")
	_, err = box.Open([]byte{9, 1, 2}, "session")
	require.ErrorIs(t, err, ErrOpen, "too short or another version")

	assert.Nil(t, box.Seal(nil, "x"))
	e, err := box.Open(nil, "x")
	require.NoError(t, err)
	assert.Empty(t, e)

	_, err = NewBox([]byte("short"), "acc_a", "per_1")
	require.Error(t, err)
}

func TestLoadKEK(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "kek")
	require.NoError(t, os.WriteFile(good, []byte(base64.StdEncoding.EncodeToString(NewDataKey())+"\n"), 0o600))
	k, err := LoadKEK(good)
	require.NoError(t, err)
	assert.Len(t, k, KeySize)

	bad := filepath.Join(dir, "bad")
	require.NoError(t, os.WriteFile(bad, []byte("c2hvcnQ="), 0o600))
	_, err = LoadKEK(bad)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "c2hvcnQ")
	_, err = LoadKEK(filepath.Join(dir, "missing"))
	require.Error(t, err)
}
