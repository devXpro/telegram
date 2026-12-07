//go:build integration

package server_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/devXpro/telegram/internal/store"
	"github.com/devXpro/telegram/internal/testmongo"
)

func TestMain(m *testing.M) { os.Exit(testmongo.Main(m)) }

// TestMarkerMongo is the marker test with the real gotd client and the Mongo store: every document of the module's
// database is searched.
func TestMarkerMongo(t *testing.T) {
	ctx := context.Background()
	name := "tt_" + strings.ToLower(rand.Text()[:10])
	st, err := store.OpenMongo(ctx, testmongo.URL(), name)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = st.Drop(context.Background())
		_ = st.Close(context.Background())
	})
	client, err := mongo.Connect(options.Client().ApplyURI(testmongo.URL()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })

	dump := func() [][]byte {
		db := client.Database(name)
		cols, err := db.ListCollectionNames(ctx, bson.D{})
		require.NoError(t, err)
		var out [][]byte
		for _, c := range cols {
			cur, err := db.Collection(c).Find(ctx, bson.D{})
			require.NoError(t, err)
			for cur.Next(ctx) {
				out = append(out, bytes.Clone(cur.Current))
			}
			require.NoError(t, cur.Err())
			require.NoError(t, cur.Close(ctx))
		}
		return out
	}
	markerLogin(t, newRig(t, rigOptions{mtproto: true, store: st, dump: dump}))
}
