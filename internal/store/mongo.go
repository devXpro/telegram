package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// DefaultDatabase is the database name when the URL names none.
const DefaultDatabase = "telegram"

const people = "people"

// Mongo is the Store of the module, in the database the deployer runs for it.
type Mongo struct {
	client *mongo.Client
	db     *mongo.Database
}

var _ Store = (*Mongo)(nil)

// record is a person's document. The id is "<account>/<person>"; account and person are kept apart too, for
// the account's queries and its delete.
type record struct {
	ID      string `bson:"_id"`
	Account string `bson:"acc"`
	Person  string `bson:"sub"`
	Key     []byte `bson:"key"`
	Session []byte `bson:"session,omitempty"`
	Self    []byte `bson:"self,omitempty"`
	State   string `bson:"state"`
	Since   int64  `bson:"since"`
	// Peers is the sealed peer cache; Get leaves it out (Peers reads it).
	Peers []byte `bson:"peers,omitempty"`
}

// withoutPeers is the projection of a record without its peer cache.
var withoutPeers = bson.M{"peers": 0}

func docID(account, person string) string { return account + "/" + person }

// OpenMongo connects to url, uses database name and makes sure the indexes exist. The error never holds the URL,
// which holds the credentials.
func OpenMongo(ctx context.Context, url, name string) (*Mongo, error) {
	client, err := mongo.Connect(options.Client().ApplyURI(url).SetServerSelectionTimeout(10 * time.Second).
		SetTimeout(30 * time.Second))
	if err != nil {
		return nil, errors.New("store: the database URL is not usable")
	}
	m := &Mongo{client: client, db: client.Database(name)}
	if err := m.Ping(ctx); err != nil {
		_ = client.Disconnect(context.Background())
		return nil, err
	}
	if _, err := m.c().Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "acc", Value: 1}}}); err != nil {
		_ = client.Disconnect(context.Background())
		return nil, fmt.Errorf("store: creating the index: %w", err)
	}
	return m, nil
}

func (m *Mongo) c() *mongo.Collection { return m.db.Collection(people) }

// Close disconnects.
func (m *Mongo) Close(ctx context.Context) error { return m.client.Disconnect(ctx) }

// Drop removes the whole database (tests).
func (m *Mongo) Drop(ctx context.Context) error { return m.db.Drop(ctx) }

// Get implements Store.
func (m *Mongo) Get(ctx context.Context, account, person string) (Person, error) {
	var r record
	err := m.c().FindOne(ctx, bson.M{"_id": docID(account, person)},
		options.FindOne().SetProjection(withoutPeers)).Decode(&r)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return Person{}, ErrNotFound
	}
	if err != nil {
		return Person{}, fmt.Errorf("store: reading a person: %w", err)
	}
	return Person{Account: r.Account, Person: r.Person, Key: r.Key, Session: r.Session, Self: r.Self, State: r.State,
		Since: r.Since}, nil
}

// Put implements Store.
func (m *Mongo) Put(ctx context.Context, p Person) error {
	r := record{ID: docID(p.Account, p.Person), Account: p.Account, Person: p.Person, Key: p.Key, Session: p.Session,
		Self: p.Self, State: p.State, Since: p.Since}
	if _, err := m.c().ReplaceOne(ctx, bson.M{"_id": r.ID}, r, options.Replace().SetUpsert(true)); err != nil {
		return fmt.Errorf("store: writing a person: %w", err)
	}
	return nil
}

// SetSession implements Store.
func (m *Mongo) SetSession(ctx context.Context, account, person string, sealed []byte) error {
	update := bson.M{"$set": bson.M{"session": sealed}}
	if len(sealed) == 0 {
		update = bson.M{"$unset": bson.M{"session": ""}}
	}
	_, err := m.c().UpdateOne(ctx, bson.M{"_id": docID(account, person), "state": StateConnected}, update)
	if err != nil {
		return fmt.Errorf("store: writing a session: %w", err)
	}
	return nil
}

// Revoke implements Store.
func (m *Mongo) Revoke(ctx context.Context, account, person string, at int64) error {
	_, err := m.c().UpdateOne(ctx, bson.M{"_id": docID(account, person)},
		bson.M{"$set": bson.M{"state": StateRevoked, "since": at}, "$unset": bson.M{"session": "", "peers": ""}})
	if err != nil {
		return fmt.Errorf("store: marking a session ended: %w", err)
	}
	return nil
}

// Peers implements Store.
func (m *Mongo) Peers(ctx context.Context, account, person string) ([]byte, error) {
	var r struct {
		Peers []byte `bson:"peers"`
	}
	err := m.c().FindOne(ctx, bson.M{"_id": docID(account, person), "state": StateConnected},
		options.FindOne().SetProjection(bson.M{"peers": 1})).Decode(&r)
	switch {
	case errors.Is(err, mongo.ErrNoDocuments):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("store: reading a peer cache: %w", err)
	}
	return r.Peers, nil
}

// SetPeers implements Store.
func (m *Mongo) SetPeers(ctx context.Context, account, person string, sealed []byte) error {
	update := bson.M{"$set": bson.M{"peers": sealed}}
	if len(sealed) == 0 {
		update = bson.M{"$unset": bson.M{"peers": ""}}
	}
	_, err := m.c().UpdateOne(ctx, bson.M{"_id": docID(account, person), "state": StateConnected}, update)
	if err != nil {
		return fmt.Errorf("store: writing a peer cache: %w", err)
	}
	return nil
}

// Delete implements Store.
func (m *Mongo) Delete(ctx context.Context, account, person string) error {
	if _, err := m.c().DeleteOne(ctx, bson.M{"_id": docID(account, person)}); err != nil {
		return fmt.Errorf("store: deleting a person: %w", err)
	}
	return nil
}

// People implements Store.
func (m *Mongo) People(ctx context.Context, account string) ([]string, error) {
	cur, err := m.c().Find(ctx, bson.M{"acc": account},
		options.Find().SetProjection(bson.M{"sub": 1}).SetSort(bson.D{{Key: "sub", Value: 1}}))
	if err != nil {
		return nil, fmt.Errorf("store: listing people: %w", err)
	}
	var rs []record
	if err := cur.All(ctx, &rs); err != nil {
		return nil, fmt.Errorf("store: listing people: %w", err)
	}
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.Person)
	}
	return out, nil
}

// DeleteAccount implements Store.
func (m *Mongo) DeleteAccount(ctx context.Context, account string) error {
	if _, err := m.c().DeleteMany(ctx, bson.M{"acc": account}); err != nil {
		return fmt.Errorf("store: deleting an account: %w", err)
	}
	return nil
}

// Ping implements Store.
func (m *Mongo) Ping(ctx context.Context) error {
	if err := m.client.Ping(ctx, nil); err != nil {
		return errors.New("store: the database does not answer")
	}
	return nil
}

// Usage implements Store: one $group per collection sums the BSON size of its documents by account ("acc"); a
// document without one, and every other collection of the database, is shared.
func (m *Mongo) Usage(ctx context.Context) (map[string]int64, int64, error) {
	names, err := m.db.ListCollectionNames(ctx, bson.M{})
	if err != nil {
		return nil, 0, fmt.Errorf("store: listing collections: %w", err)
	}
	accounts := map[string]int64{}
	var shared int64
	for _, n := range names {
		var by any // nil: the whole collection is shared
		if n == people {
			by = "$acc"
		}
		cur, err := m.db.Collection(n).Aggregate(ctx, mongo.Pipeline{{{Key: "$group", Value: bson.M{
			"_id": by, "bytes": bson.M{"$sum": bson.M{"$bsonSize": "$$ROOT"}}}}}})
		if err != nil {
			return nil, 0, fmt.Errorf("store: measuring %s: %w", n, err)
		}
		var groups []struct {
			ID    bson.RawValue `bson:"_id"`
			Bytes int64         `bson:"bytes"`
		}
		if err := cur.All(ctx, &groups); err != nil {
			return nil, 0, fmt.Errorf("store: measuring %s: %w", n, err)
		}
		for _, g := range groups {
			if acc, ok := g.ID.StringValueOK(); ok && acc != "" {
				accounts[acc] += g.Bytes
			} else {
				shared += g.Bytes
			}
		}
	}
	return accounts, shared, nil
}

// Dump returns every document of every collection as raw BSON, for tests that look for what must never be stored.
func (m *Mongo) Dump(ctx context.Context) ([][]byte, error) {
	names, err := m.db.ListCollectionNames(ctx, bson.M{})
	if err != nil {
		return nil, err
	}
	var out [][]byte
	for _, n := range names {
		cur, err := m.db.Collection(n).Find(ctx, bson.M{})
		if err != nil {
			return nil, err
		}
		for cur.Next(ctx) {
			out = append(out, append([]byte(nil), cur.Current...))
		}
		if err := cur.Close(ctx); err != nil {
			return nil, err
		}
	}
	return out, nil
}
