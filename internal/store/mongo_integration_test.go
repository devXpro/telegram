//go:build integration

package store_test

import (
	"context"
	"crypto/rand"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/internal/store"
	"github.com/devXpro/telegram/internal/store/storetest"
	"github.com/devXpro/telegram/internal/testmongo"
)

func TestMain(m *testing.M) { os.Exit(testmongo.Main(m)) }

func TestMongo(t *testing.T) {
	storetest.Run(t, func(t *testing.T) store.Store {
		ctx := context.Background()
		name := "tt_" + strings.ToLower(rand.Text()[:10])
		s, err := store.OpenMongo(ctx, testmongo.URL(), name)
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = s.Drop(context.Background())
			_ = s.Close(context.Background())
		})
		return s
	})
}
