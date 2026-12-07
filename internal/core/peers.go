package core

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"sync"

	"github.com/devXpro/telegram/internal/vault"
	"github.com/devXpro/telegram/pkg/tglite"
)

// fieldPeers is the vault field of the peer cache.
const fieldPeers = "peers"

// peerStore is a person's tglite.PeerStore: the access hashes of the users and channels they met (secrets of their
// account), all in one blob sealed with their data key (AAD telegram/<acc>/<sub>/peers) in their record. It is read
// at the first lookup and written whenever a record changes, only while the person is connected (store.SetPeers), so
// a client that outlives its person never brings the cache back; an erasure, a revoked session and a new login drop
// it with the record.
type peerStore struct {
	s   *Service
	c   Caller
	box *vault.Box

	mu     sync.Mutex
	loaded bool
	recs   map[tglite.Peer]tglite.PeerRecord
}

var _ tglite.PeerStore = (*peerStore)(nil)

// load reads the stored cache once; call with ps.mu held.
func (ps *peerStore) load(ctx context.Context) error {
	if ps.loaded {
		return nil
	}
	sealedPeers, err := ps.s.st.Peers(ctx, ps.c.Acc, ps.c.Sub)
	if err != nil {
		return err
	}
	raw, err := ps.box.Open(sealedPeers, fieldPeers)
	if err != nil {
		return err
	}
	ps.recs = map[tglite.Peer]tglite.PeerRecord{}
	if raw != nil {
		var list []tglite.PeerRecord
		if err := json.Unmarshal(raw, &list); err != nil {
			return err
		}
		for _, r := range list {
			ps.recs[r.Peer.Key()] = r
		}
	}
	ps.loaded = true
	return nil
}

// LoadPeer implements tglite.PeerStore.
func (ps *peerStore) LoadPeer(ctx context.Context, key tglite.Peer) (tglite.PeerRecord, bool, error) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if err := ps.load(ctx); err != nil {
		return tglite.PeerRecord{}, false, err
	}
	r, ok := ps.recs[key.Key()]
	return r, ok, nil
}

// SavePeers implements tglite.PeerStore: the whole cache is sealed and written again.
func (ps *peerStore) SavePeers(ctx context.Context, recs []tglite.PeerRecord) error {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if err := ps.load(ctx); err != nil {
		return err
	}
	for _, r := range recs {
		ps.recs[r.Peer.Key()] = r
	}
	list := slices.SortedFunc(maps.Values(ps.recs), func(a, b tglite.PeerRecord) int {
		if a.Peer.Kind != b.Peer.Kind {
			return int(a.Peer.Kind) - int(b.Peer.Kind)
		}
		switch {
		case a.Peer.ID < b.Peer.ID:
			return -1
		case a.Peer.ID > b.Peer.ID:
			return 1
		}
		return 0
	})
	raw, err := json.Marshal(list)
	if err != nil {
		return err
	}
	return ps.s.st.SetPeers(ctx, ps.c.Acc, ps.c.Sub, ps.box.Seal(raw, fieldPeers))
}
