package tglite

import (
	"fmt"
	"slices"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
)

// zeroObject builds a constructor of TDLib's schema with the fields of set and every other required field at its
// zero value; it panics on a required field of a type without one (an object: pass it in set).
func zeroObject(name string, set ...tl.Field) *tl.Object {
	c := tdlib.Schema().Constructor(name)
	if c == nil {
		panic("no constructor " + name)
	}
	o := &tl.Object{Name: name}
	for _, p := range c.Params {
		if p.Optional() || p.Type.Kind() == tl.KindFlags {
			continue
		}
		if slices.ContainsFunc(set, func(f tl.Field) bool { return f.Name == p.Name }) {
			continue
		}
		o.Fields = append(o.Fields, tl.F(p.Name, zeroValue(p.Type)))
	}
	o.Fields = append(o.Fields, set...)
	return o
}

func zeroValue(t *tl.Type) tl.Value {
	switch t.Kind() {
	case tl.KindInt:
		return int32(0)
	case tl.KindLong:
		return int64(0)
	case tl.KindDouble:
		return 0.0
	case tl.KindString:
		return ""
	case tl.KindBytes:
		return []byte{}
	case tl.KindBool:
		return false
	case tl.KindVector, tl.KindBareVector:
		return []tl.Value{}
	case tl.KindInt128:
		return tl.Int128{}
	case tl.KindInt256:
		return tl.Int256{}
	default:
		panic(fmt.Sprintf("no zero value for %s", t))
	}
}

// wire returns o as the client reads it off the wire: encoded, then decoded as its type.
func wire(t *testing.T, o *tl.Object) *tl.Object {
	t.Helper()
	s := tdlib.Schema()
	var b bin.Buffer
	require.NoError(t, s.Encode(&b, o))
	v, err := s.Decode(&b, s.Constructor(o.Name).Result.String(), tl.DefaultLimits)
	require.NoError(t, err)
	d, ok := v.(*tl.Object)
	require.True(t, ok)
	return d
}

// testAuthorization is an auth.authorization of the user id, for the answers of login steps.
func testAuthorization(id int64) *tl.Object {
	return zeroObject("auth.authorization", tl.F("user", tl.Obj("userEmpty", tl.F("id", id))))
}
