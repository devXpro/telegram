package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/internal/testlog"
)

func secrets(t *testing.T, id, hash string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "TG_API_ID"), []byte(id), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "TG_API_HASH"), []byte(hash), 0o600))
	return dir
}

// TestTelegramApp: the module starts without a usable app (the hub's sandbox gives placeholders) and never says the
// values it read.
func TestTelegramApp(t *testing.T) {
	log, logs := testlog.New()
	for _, c := range []struct{ id, hash string }{
		{"hubctl-placeholder", "hubctl-placeholder"}, {"0", "abc"}, {"-5", "abc"}, {"12345", ""},
	} {
		d, err := telegramApp(secrets(t, c.id, c.hash), log)
		require.Error(t, err, c)
		require.Nil(t, d, "no Dialer, not a nil pointer in an interface")
		require.NotContains(t, err.Error(), c.id)
	}
	d, err := telegramApp("", log)
	require.Error(t, err)
	require.Nil(t, d)

	d, err = telegramApp(secrets(t, " 12345\n", "0123456789abcdef0123456789abcdef\n"), log)
	require.NoError(t, err)
	require.NotNil(t, d)
	require.NotContains(t, logs.String(), "0123456789abcdef")
}

func TestDatabaseName(t *testing.T) {
	require.Equal(t, "telegram", databaseName("mongodb://user:pass@db:27017"))
	require.Equal(t, "telegram", databaseName("mongodb://user:pass@db:27017/?authSource=admin"))
	require.Equal(t, "mod_telegram", databaseName("mongodb://user:pass@db:27017/mod_telegram?authSource=admin"))
}
