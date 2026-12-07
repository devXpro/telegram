package tglite

import (
	"context"
	"errors"
	"sync"

	"github.com/devXpro/telegram/pkg/tl"
)

// Peers: the person's access hashes, learned from every users and chats vector the Messenger sees, kept in memory
// and in the caller's PeerStore.
//
// Telegram addresses a user or a channel by its id and the person's access hash for it. Full objects carry that hash.
// A min object (user.min, channel.min: seen in a big group or a channel without the person having "met" it) carries
// none that works on its own: it is reachable only through a message it was seen in (inputPeerUserFromMessage,
// inputPeerChannelFromMessage). So:
//
//   - a full object's hash always replaces what the cache holds;
//   - a min object never replaces a full record; it is recorded only when the cache has nothing for the peer and a
//     message names it (as the sender or the forward's author), with that message as the way to reach it;
//   - basic groups need no hash and are not recorded.

// PeerRecord is what the cache keeps about one user or channel.
type PeerRecord struct {
	// Peer is the user or channel with its access hash; for a min-only record the hash is zero.
	Peer Peer
	// Min marks a peer known only from min objects: reachable through the message FromPeer/FromMsgID.
	Min       bool
	FromPeer  Peer
	FromMsgID int
}

// PeerStore keeps a person's peer records. The module implements it encrypted per person; the records hold access
// hashes, which are secrets of the person's account. Calls may come from several goroutines.
type PeerStore interface {
	// LoadPeer returns the record of the peer with key's Kind and ID; false if there is none.
	LoadPeer(ctx context.Context, key Peer) (PeerRecord, bool, error)
	// SavePeers stores records, each replacing the record of the same peer.
	SavePeers(ctx context.Context, recs []PeerRecord) error
}

// MemoryPeerStore is a PeerStore in memory. The zero value is ready.
type MemoryPeerStore struct {
	mu   sync.Mutex
	recs map[Peer]PeerRecord
}

// LoadPeer implements PeerStore.
func (s *MemoryPeerStore) LoadPeer(_ context.Context, key Peer) (PeerRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.recs[key.Key()]
	return r, ok, nil
}

// SavePeers implements PeerStore.
func (s *MemoryPeerStore) SavePeers(_ context.Context, recs []PeerRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recs == nil {
		s.recs = map[Peer]PeerRecord{}
	}
	for _, r := range recs {
		s.recs[r.Peer.Key()] = r
	}
	return nil
}

// Len is the number of records.
func (s *MemoryPeerStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.recs)
}

// ErrUnknownPeer is matched by an *UnknownPeerError.
var ErrUnknownPeer = errors.New("tglite: unknown peer")

// UnknownPeerError is a user or channel the cache has no access hash for: the module has not seen it in a chat list,
// a history or a search yet.
type UnknownPeerError struct {
	Ref string // the peer's ref, such as "u123"
}

func (e *UnknownPeerError) Error() string { return "tglite: unknown peer " + e.Ref }

// Is makes errors.Is(err, ErrUnknownPeer) true.
func (e *UnknownPeerError) Is(target error) bool { return target == ErrUnknownPeer }

// Peers is a person's peer cache over a PeerStore: memory first, the store on a miss. Safe for concurrent use.
type Peers struct {
	store PeerStore
	mu    sync.Mutex
	recs  map[Peer]PeerRecord
	self  int64
}

// NewPeers returns a cache over store; a nil store keeps the records in memory only.
func NewPeers(store PeerStore) *Peers {
	if store == nil {
		store = &MemoryPeerStore{}
	}
	return &Peers{store: store, recs: map[Peer]PeerRecord{}}
}

// SetSelf sets the person's own user id (also learned from a user object flagged self).
func (p *Peers) SetSelf(id int64) {
	p.mu.Lock()
	p.self = id
	p.mu.Unlock()
}

// Self is the person's own user id; 0 until known.
func (p *Peers) Self() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.self
}

// Learn records the access hashes of ent and the ways to reach the min peers msgs name, then saves what changed in
// the store. The memory is updated even when saving fails (the error is returned).
func (p *Peers) Learn(ctx context.Context, ent Entities, msgs []Message) error {
	var changed []PeerRecord
	p.mu.Lock()
	full := func(peer Peer) {
		if peer.ID == 0 || peer.AccessHash == 0 {
			return
		}
		rec := PeerRecord{Peer: peer}
		if old, ok := p.recs[peer.Key()]; !ok || old != rec {
			p.recs[peer.Key()] = rec
			changed = append(changed, rec)
		}
	}
	for _, u := range ent.Users {
		if u.Self {
			p.self = u.ID
		}
		if !u.Min {
			full(u.Peer())
		}
	}
	for _, c := range ent.Channels {
		if !c.Min {
			full(c.Peer())
		}
	}
	isMin := func(peer Peer) bool {
		switch peer.Kind {
		case PeerUser:
			u, ok := ent.User(peer.ID)
			return ok && u.Min
		case PeerChannel:
			c, ok := ent.Channel(peer.ID)
			return ok && c.Min
		}
		return false
	}
	for i := range msgs {
		m := &msgs[i]
		if m.ID == 0 || m.Peer.IsZero() {
			continue
		}
		for _, seen := range []*Peer{m.From, forwardFrom(m.Forward)} {
			if seen == nil || !isMin(*seen) {
				continue
			}
			if _, ok := p.recs[seen.Key()]; ok {
				continue
			}
			rec := PeerRecord{Peer: seen.Key(), Min: true, FromPeer: m.Peer, FromMsgID: m.ID}
			p.recs[seen.Key()] = rec
			changed = append(changed, rec)
		}
	}
	p.mu.Unlock()
	if len(changed) == 0 {
		return nil
	}
	return p.store.SavePeers(ctx, changed)
}

func forwardFrom(f *Forward) *Peer {
	if f == nil {
		return nil
	}
	return f.From
}

// Lookup returns the record of a user or channel: from memory, else from the store.
func (p *Peers) Lookup(ctx context.Context, key Peer) (PeerRecord, bool, error) {
	key = key.Key()
	p.mu.Lock()
	rec, ok := p.recs[key]
	p.mu.Unlock()
	if ok {
		return rec, true, nil
	}
	rec, ok, err := p.store.LoadPeer(ctx, key)
	if err != nil || !ok {
		return PeerRecord{}, false, err
	}
	p.mu.Lock()
	if _, have := p.recs[key]; !have {
		p.recs[key] = rec
	}
	p.mu.Unlock()
	return rec, true, nil
}

// Resolve turns a module ref (u…, g…, c…) into a Peer with its access hash. ErrBadRef for a malformed ref; an
// *UnknownPeerError for a user or channel the cache does not know. The person's own account and basic groups need no
// hash. A min-only peer resolves with a zero hash: InputPeer reaches it through its message.
func (p *Peers) Resolve(ctx context.Context, ref string) (Peer, error) {
	peer, err := ParseRef(ref)
	if err != nil {
		return Peer{}, err
	}
	if peer.Kind == PeerChat || peer.Kind == PeerUser && peer.ID == p.Self() {
		return peer, nil
	}
	rec, ok, err := p.Lookup(ctx, peer)
	switch {
	case err != nil:
		return Peer{}, err
	case !ok:
		return Peer{}, &UnknownPeerError{Ref: ref}
	}
	return rec.Peer, nil
}

// InputPeer is the TL InputPeer of a peer: inputPeerSelf for the person, inputPeerChat for a basic group, else
// inputPeerUser or inputPeerChannel with the peer's access hash (its own, or the cache's), or for a min-only peer
// inputPeerUserFromMessage or inputPeerChannelFromMessage. An *UnknownPeerError when there is no way to it.
func (p *Peers) InputPeer(ctx context.Context, peer Peer) (*tl.Object, error) {
	return p.inputPeer(ctx, peer, true)
}

func (p *Peers) inputPeer(ctx context.Context, peer Peer, viaMessage bool) (*tl.Object, error) {
	switch peer.Kind {
	case PeerChat:
		return tl.Obj("inputPeerChat", tl.F("chat_id", peer.ID)), nil
	case PeerUser:
		if peer.ID == p.Self() && peer.ID != 0 {
			return tl.Obj("inputPeerSelf"), nil
		}
	case PeerChannel:
	default:
		return nil, &UnknownPeerError{Ref: peer.Ref()}
	}
	rec, err := p.record(ctx, peer)
	if err != nil {
		return nil, err
	}
	if !rec.Min {
		if peer.Kind == PeerUser {
			return tl.Obj("inputPeerUser", tl.F("user_id", peer.ID), tl.F("access_hash", rec.Peer.AccessHash)), nil
		}
		return tl.Obj("inputPeerChannel", tl.F("channel_id", peer.ID),
			tl.F("access_hash", rec.Peer.AccessHash)), nil
	}
	if !viaMessage {
		return nil, &UnknownPeerError{Ref: peer.Ref()}
	}
	// The message's own chat must be reachable directly: one level, never a chain of min peers.
	in, err := p.inputPeer(ctx, rec.FromPeer, false)
	if err != nil {
		return nil, &UnknownPeerError{Ref: peer.Ref()}
	}
	if peer.Kind == PeerUser {
		return tl.Obj("inputPeerUserFromMessage", tl.F("peer", in), tl.F("msg_id", rec.FromMsgID),
			tl.F("user_id", peer.ID)), nil
	}
	return tl.Obj("inputPeerChannelFromMessage", tl.F("peer", in), tl.F("msg_id", rec.FromMsgID),
		tl.F("channel_id", peer.ID)), nil
}

// record is the way to a user or channel: peer's own hash, else the cache's record.
func (p *Peers) record(ctx context.Context, peer Peer) (PeerRecord, error) {
	if peer.AccessHash != 0 {
		return PeerRecord{Peer: peer}, nil
	}
	rec, ok, err := p.Lookup(ctx, peer)
	switch {
	case err != nil:
		return PeerRecord{}, err
	case !ok:
		return PeerRecord{}, &UnknownPeerError{Ref: peer.Ref()}
	}
	return rec, nil
}

// InputChannel is the TL InputChannel of a channel or supergroup: inputChannel, or inputChannelFromMessage for a
// min-only one.
func (p *Peers) InputChannel(ctx context.Context, peer Peer) (*tl.Object, error) {
	if peer.Kind != PeerChannel {
		return nil, &UnknownPeerError{Ref: peer.Ref()}
	}
	in, err := p.InputPeer(ctx, peer)
	if err != nil {
		return nil, err
	}
	if in.Is("inputPeerChannelFromMessage") {
		return &tl.Object{Name: "inputChannelFromMessage", Fields: in.Fields}, nil
	}
	return &tl.Object{Name: "inputChannel", Fields: in.Fields}, nil
}

// InputUser is the TL InputUser of a user: inputUserSelf for the person, inputUser, or inputUserFromMessage for a
// min-only one.
func (p *Peers) InputUser(ctx context.Context, peer Peer) (*tl.Object, error) {
	if peer.Kind != PeerUser {
		return nil, &UnknownPeerError{Ref: peer.Ref()}
	}
	in, err := p.InputPeer(ctx, peer)
	if err != nil {
		return nil, err
	}
	switch in.Name {
	case "inputPeerSelf":
		return tl.Obj("inputUserSelf"), nil
	case "inputPeerUserFromMessage":
		return &tl.Object{Name: "inputUserFromMessage", Fields: in.Fields}, nil
	}
	return &tl.Object{Name: "inputUser", Fields: in.Fields}, nil
}

// offsetPeer is the InputPeer of a pagination offset: Telegram uses it only to order results, so a peer the cache
// does not know goes with a zero hash (as TDLib does), and the zero Peer is inputPeerEmpty.
func (p *Peers) offsetPeer(ctx context.Context, peer Peer) *tl.Object {
	if peer.IsZero() {
		return tl.Obj("inputPeerEmpty")
	}
	if in, err := p.inputPeer(ctx, peer, false); err == nil {
		return in
	}
	switch peer.Kind {
	case PeerUser:
		return tl.Obj("inputPeerUser", tl.F("user_id", peer.ID), tl.F("access_hash", int64(0)))
	case PeerChannel:
		return tl.Obj("inputPeerChannel", tl.F("channel_id", peer.ID), tl.F("access_hash", int64(0)))
	}
	return tl.Obj("inputPeerEmpty")
}
