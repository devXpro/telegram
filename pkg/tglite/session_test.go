package tglite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/gotd/td/crypto"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// testKey is a synthetic auth key: every byte is seed+i.
func testKey(seed byte) crypto.AuthKey {
	var k crypto.Key
	for i := range k {
		k[i] = seed + byte(i)
	}
	return k.WithID()
}

func testSession() Session {
	k := testKey(9)
	return Session{
		HomeDC: 2,
		UserID: 1001,
		DCs: map[int]DCAuth{
			2: dcAuthOf(testKey(1), 0x1111222233334444),
			4: {Key: k.Value[:], KeyID: k.IntID(), Salt: -77, Imported: true},
		},
	}
}

func TestAuthKeyRoundTrip(t *testing.T) {
	k := testKey(3)
	a := dcAuthOf(k, 99)
	require.Len(t, a.Key, keySize)
	require.Equal(t, k.IntID(), a.KeyID)
	require.Equal(t, k.IntID(), keyIDOf(a.Key))
	require.Equal(t, int64(99), a.Salt)
	require.Equal(t, k, authKeyOf(a))
	// The DCAuth does not share the key's bytes.
	a.Key[0]++
	require.NotEqual(t, k, authKeyOf(a))

	require.True(t, authKeyOf(DCAuth{}).Zero())
	require.True(t, authKeyOf(DCAuth{Key: []byte{1, 2, 3}}).Zero())
}

func TestSessionValidate(t *testing.T) {
	require.NoError(t, testSession().validate())
	require.NoError(t, Session{HomeDC: 1}.validate())

	k1 := testKey(1)
	for name, s := range map[string]Session{
		"no home DC":   {},
		"negative DC":  {HomeDC: 2, DCs: map[int]DCAuth{-1: dcAuthOf(k1, 0)}},
		"short key":    {HomeDC: 2, DCs: map[int]DCAuth{2: {Key: make([]byte, 255)}}},
		"no key":       {HomeDC: 2, DCs: map[int]DCAuth{2: {}}},
		"id mismatch":  {HomeDC: 2, DCs: map[int]DCAuth{2: {Key: k1.Value[:], KeyID: testKey(2).IntID()}}},
		"id of no key": {HomeDC: 2, DCs: map[int]DCAuth{2: {Key: make([]byte, 256), KeyID: 1}}},
	} {
		require.Error(t, s.validate(), name)
	}
}

func TestSessionClone(t *testing.T) {
	s := testSession()
	c := s.Clone()
	require.Equal(t, s, c)
	c.DCs[2].Key[0]++
	c.DCs[5] = DCAuth{}
	require.NotEqual(t, s.DCs[2].Key[0], c.DCs[2].Key[0])
	require.NotContains(t, s.DCs, 5)
	require.Nil(t, Session{HomeDC: 2}.Clone().DCs)
}

func TestDCAuthEqual(t *testing.T) {
	a := dcAuthOf(testKey(1), 5)
	require.True(t, a.equal(a.clone()))
	b := a.clone()
	b.Salt++
	require.False(t, a.equal(b))
	b = a.clone()
	b.Imported = true
	require.False(t, a.equal(b))
	require.False(t, a.equal(dcAuthOf(testKey(2), 5)))
}

// secretForms are the ways a session's secrets could leak into text: the key bytes (hex, decimal, base64 via JSON
// is checked separately), the key id and the salt in decimal and hex.
func secretForms(s Session) []string {
	var out []string
	for _, a := range s.DCs {
		out = append(out,
			fmt.Sprintf("%x", a.Key[:8]),
			fmt.Sprintf("%d", a.Key[:8]),
			strings.Trim(fmt.Sprintf("%d", a.Key[:4]), "[]"),
			strconv.FormatInt(a.KeyID, 10),
			strconv.FormatInt(a.KeyID, 16),
			strconv.FormatInt(a.Salt, 10),
			strconv.FormatInt(a.Salt, 16),
		)
	}
	return out
}

func TestSessionShowsNoSecrets(t *testing.T) {
	s := testSession()
	var logs bytes.Buffer
	log := zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewDevelopmentEncoderConfig()), zapcore.AddSync(&logs),
		zap.DebugLevel))
	log.Info("session", zap.Object("session", s), zap.Object("dc", s.DCs[2]), zap.Any("any", s),
		zap.Any("auth", s.DCs[4]), zap.Stringer("str", s))
	texts := []string{
		s.String(), s.GoString(),
		fmt.Sprintf("%v %+v %#v %s", s, s, s, s),
		fmt.Sprintf("%v %+v %#v %s", s.DCs[2], s.DCs[2], s.DCs[2], s.DCs[2]),
		fmt.Sprintf("%v %+v", &s, s.DCs),
		logs.String(),
	}
	for _, text := range texts {
		for _, secret := range secretForms(s) {
			require.NotContains(t, text, secret)
		}
	}
	require.Equal(t, "tglite.Session{home DC 2, logged in: true, keys for DCs [2 4]}", s.String())
	require.Equal(t, "tglite.DCAuth{key: true, imported: true}", s.DCs[4].String())
	require.Contains(t, logs.String(), `"session":{"home_dc":2,"logged_in":true,"dcs":[2,4]}`)
}

func TestSessionJSON(t *testing.T) {
	s := testSession()
	raw, err := json.Marshal(s)
	require.NoError(t, err)
	var back Session
	require.NoError(t, json.Unmarshal(raw, &back))
	require.Equal(t, s, back)
	require.NoError(t, back.validate())
}

func TestMemoryStore(t *testing.T) {
	ctx := context.Background()
	var empty MemoryStore
	_, err := empty.Load(ctx)
	require.ErrorIs(t, err, ErrNoSession)

	s := testSession()
	m := NewMemoryStore(s)
	s.DCs[2].Key[0]++ // the store holds its own copy
	got, err := m.Load(ctx)
	require.NoError(t, err)
	require.Equal(t, testSession(), got)
	got.DCs[2].Key[0]++ // and hands out copies
	again, err := m.Load(ctx)
	require.NoError(t, err)
	require.Equal(t, testSession(), again)

	require.Zero(t, m.Saves())
	saved := Session{HomeDC: 4}
	require.NoError(t, m.Save(ctx, saved))
	require.Equal(t, 1, m.Saves())
	got, err = m.Load(ctx)
	require.NoError(t, err)
	require.Equal(t, saved, got)
}

type failingStore struct{ err error }

func (f failingStore) Load(context.Context) (Session, error) { return Session{}, f.err }
func (f failingStore) Save(context.Context, Session) error   { return f.err }

func TestLoadSession(t *testing.T) {
	ctx := context.Background()
	s, err := loadSession(ctx, &MemoryStore{}, 3)
	require.NoError(t, err)
	require.Equal(t, Session{HomeDC: 3}, s)

	s, err = loadSession(ctx, NewMemoryStore(testSession()), 3)
	require.NoError(t, err)
	require.Equal(t, testSession(), s)

	broken := errors.New("disk on fire")
	_, err = loadSession(ctx, failingStore{err: broken}, 2)
	require.ErrorIs(t, err, broken)

	_, err = loadSession(ctx, NewMemoryStore(Session{HomeDC: 2, DCs: map[int]DCAuth{2: {Key: []byte{1}}}}), 2)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "[1]")
}
