package tglitetest

import (
	"fmt"
	"slices"
	"strings"

	"github.com/devXpro/telegram/pkg/tglite"
	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
)

// Object builds a constructor of TDLib's schema with the given fields; every other required field gets a zero value:
// 0, "", empty bytes, false, an empty vector, or for an object the type's simplest constructor (an "…Empty" one when
// the type has it), itself filled the same way. It panics on a name the schema does not have: a test's mistake.
func Object(name string, fields ...tl.Field) *tl.Object {
	o, err := zeroObject(name, fields, 0)
	if err != nil {
		panic(err)
	}
	return o
}

// maxZeroDepth bounds the nesting of filled-in objects.
const maxZeroDepth = 6

func zeroObject(name string, set []tl.Field, depth int) (*tl.Object, error) {
	c := tdlib.Schema().Constructor(name)
	if c == nil {
		return nil, fmt.Errorf("tglitetest: no constructor %s", name)
	}
	o := &tl.Object{Name: name}
	for _, p := range c.Params {
		if p.Optional() || p.Type.Kind() == tl.KindFlags {
			continue
		}
		if slices.ContainsFunc(set, func(f tl.Field) bool { return f.Name == p.Name }) {
			continue
		}
		v, err := zeroValue(p.Type, depth)
		if err != nil {
			return nil, fmt.Errorf("tglitetest: %s.%s: %w", name, p.Name, err)
		}
		o.Fields = append(o.Fields, tl.F(p.Name, v))
	}
	o.Fields = append(o.Fields, set...)
	return o, nil
}

func zeroValue(t *tl.Type, depth int) (tl.Value, error) {
	switch t.Kind() {
	case tl.KindInt:
		return int32(0), nil
	case tl.KindLong:
		return int64(0), nil
	case tl.KindDouble:
		return 0.0, nil
	case tl.KindString:
		return "", nil
	case tl.KindBytes:
		return []byte{}, nil
	case tl.KindBool:
		return false, nil
	case tl.KindVector, tl.KindBareVector:
		return []tl.Value{}, nil
	case tl.KindInt128:
		return tl.Int128{}, nil
	case tl.KindInt256:
		return tl.Int256{}, nil
	case tl.KindObject:
		if depth >= maxZeroDepth {
			return nil, fmt.Errorf("no zero value of %s this deep", t)
		}
		return zeroObject(simplest(t.Constructors()).Name, nil, depth+1)
	case tl.KindBareObject:
		if depth >= maxZeroDepth {
			return nil, fmt.Errorf("no zero value of %s this deep", t)
		}
		return zeroObject(t.Constructor().Name, nil, depth+1)
	}
	return nil, fmt.Errorf("no zero value of %s", t)
}

// simplest is the constructor to fill an object of a type with: an "…Empty" one, else the one with the fewest
// required params.
func simplest(ctors []*tl.Combinator) *tl.Combinator {
	best, bestN := ctors[0], -1
	for _, c := range ctors {
		if strings.HasSuffix(c.Name, "Empty") {
			return c
		}
		n := 0
		for _, p := range c.Params {
			if !p.Optional() && p.Type.Kind() != tl.KindFlags {
				n++
			}
		}
		if bestN < 0 || n < bestN {
			best, bestN = c, n
		}
	}
	return best
}

// peerObject is the TL Peer of p.
func peerObject(p tglite.Peer) *tl.Object {
	switch p.Kind {
	case tglite.PeerUser:
		return tl.Obj("peerUser", tl.F("user_id", p.ID))
	case tglite.PeerChat:
		return tl.Obj("peerChat", tl.F("chat_id", p.ID))
	default:
		return tl.Obj("peerChannel", tl.F("channel_id", p.ID))
	}
}

// field helpers over decoded objects: the zero value on a miss.

func intOf(o *tl.Object, name string) int {
	v, _ := o.Int(name)
	return int(v)
}

func longOf(o *tl.Object, name string) int64 {
	v, _ := o.Long(name)
	return v
}

func strOf(o *tl.Object, name string) string {
	v, _ := o.Str(name)
	return v
}

func bytesOf(o *tl.Object, name string) []byte {
	v, _ := o.Bytes(name)
	return v
}

func flagOf(o *tl.Object, name string) bool {
	v, _ := o.Bool(name)
	return v
}

func objOf(o *tl.Object, name string) *tl.Object {
	v, _ := o.Obj(name)
	return v
}

func intsOf(o *tl.Object, name string) []int {
	l, _ := o.List(name)
	out := make([]int, 0, len(l))
	for _, v := range l {
		if x, ok := v.(int32); ok {
			out = append(out, int(x))
		}
	}
	return out
}

func longsOf(o *tl.Object, name string) []int64 {
	l, _ := o.List(name)
	out := make([]int64, 0, len(l))
	for _, v := range l {
		if x, ok := v.(int64); ok {
			out = append(out, x)
		}
	}
	return out
}

func objsOf(o *tl.Object, name string) []*tl.Object {
	l, _ := o.List(name)
	out := make([]*tl.Object, 0, len(l))
	for _, v := range l {
		if x, ok := v.(*tl.Object); ok && x != nil {
			out = append(out, x)
		}
	}
	return out
}
