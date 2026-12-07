package tl

import (
	"encoding/binary"
	"math"
	"strconv"

	"github.com/gotd/td/bin"
)

// maxEncodeDepth bounds nesting on encode, so a cyclic value fails instead of exhausting the stack.
const maxEncodeDepth = 1024

// maxStringLen is the longest string or bytes value TL can carry (a 3-byte length).
const maxStringLen = 1<<24 - 1

// Encode appends the boxed serialization of o (its id, then its fields) to b. o names a constructor or, failing
// that, a function. The value is checked against the schema as it is written: names, required fields, Go types,
// the constructors of boxed fields, and flags bits shared by several fields. On error b is left as it was.
func (s *Schema) Encode(b *bin.Buffer, o *Object) error {
	if o == nil {
		return encodeErr("nil object")
	}
	c := s.ctorByName[o.Name]
	if c == nil {
		c = s.fnByName[o.Name]
	}
	if c == nil {
		return encodeErr("no constructor or function %q", o.Name)
	}
	e := encoder{s: s, buf: b.Buf}
	if _, err := e.boxed(c, o, 0); err != nil {
		return finish(err)
	}
	b.Buf = e.buf
	return nil
}

// EncodeValue appends v serialized as the type expression typ (see [Schema.Type]) to b, for values that are not a
// boxed object: a Bool, a Vector<…>, a primitive or a bare constructor. Checks and errors are those of Encode.
func (s *Schema) EncodeValue(b *bin.Buffer, typ string, v Value) error {
	t, err := s.Type(typ)
	if err != nil {
		return err
	}
	e := encoder{s: s, buf: b.Buf}
	if _, err := e.value(t, v, 0); err != nil {
		return finish(err)
	}
	b.Buf = e.buf
	return nil
}

type encoder struct {
	s   *Schema
	buf []byte
}

func (e *encoder) u32(v uint32) { e.buf = binary.LittleEndian.AppendUint32(e.buf, v) }
func (e *encoder) u64(v uint64) { e.buf = binary.LittleEndian.AppendUint64(e.buf, v) }

func putStr[S ~string | ~[]byte](e *encoder, s S) error {
	n := len(s)
	if n > maxStringLen {
		return encodeErr("%d bytes is longer than TL allows (%d)", n, maxStringLen)
	}
	head := 1
	if n <= 253 {
		e.buf = append(e.buf, byte(n))
	} else {
		head = 4
		e.buf = append(e.buf, 254, byte(n), byte(n>>8), byte(n>>16)) //nolint:gosec // G115: the 3-byte length, n < 1<<24
	}
	e.buf = append(e.buf, s...)
	for pad := (head + n) & 3; pad != 0 && pad < 4; pad++ {
		e.buf = append(e.buf, 0)
	}
	return nil
}

func typeErr(t *Type, v Value) error {
	return encodeErr("%s needs %s, not %T", t, goTypeOf(t), v)
}

// goTypeOf names the Go types the encoder takes for a TL type.
func goTypeOf(t *Type) string {
	switch t.kind {
	case KindInt:
		return "int32 or int"
	case KindLong:
		return "int64 or int"
	case KindDouble:
		return "float64"
	case KindString:
		return "string"
	case KindBytes:
		return "[]byte"
	case KindInt128:
		return "tl.Int128"
	case KindInt256:
		return "tl.Int256"
	case KindBool, KindTrue:
		return "bool"
	case KindVector, KindBareVector:
		return "[]tl.Value or a typed slice"
	case KindCall:
		return "*tl.Request or a *tl.Object of a function"
	}
	return "*tl.Object"
}

// value encodes v as t. For a !X param it returns the result type of the nested call.
func (e *encoder) value(t *Type, v Value, depth int) (*Type, error) {
	switch t.kind {
	case KindInt:
		switch x := v.(type) {
		case int32:
			e.u32(uint32(x)) //nolint:gosec // G115: the bits of a TL int
		case int:
			if x < math.MinInt32 || x > math.MaxInt32 {
				return nil, encodeErr("%d does not fit an int", x)
			}
			e.u32(uint32(int32(x))) //nolint:gosec // G115: range-checked above
		default:
			return nil, typeErr(t, v)
		}
	case KindLong:
		switch x := v.(type) {
		case int64:
			e.u64(uint64(x)) //nolint:gosec // G115: the bits of a TL long
		case int:
			e.u64(uint64(int64(x))) //nolint:gosec // G115: the bits of a TL long
		default:
			return nil, typeErr(t, v)
		}
	case KindDouble:
		x, ok := v.(float64)
		if !ok {
			return nil, typeErr(t, v)
		}
		e.u64(math.Float64bits(x))
	case KindString:
		x, ok := v.(string)
		if !ok {
			return nil, typeErr(t, v)
		}
		return nil, putStr(e, x)
	case KindBytes:
		x, ok := v.([]byte)
		if !ok {
			return nil, typeErr(t, v)
		}
		return nil, putStr(e, x)
	case KindInt128:
		x, ok := v.(Int128)
		if !ok {
			return nil, typeErr(t, v)
		}
		e.buf = append(e.buf, x[:]...)
	case KindInt256:
		x, ok := v.(Int256)
		if !ok {
			return nil, typeErr(t, v)
		}
		e.buf = append(e.buf, x[:]...)
	case KindBool:
		x, ok := v.(bool)
		if !ok {
			return nil, typeErr(t, v)
		}
		if x {
			e.u32(boolTrueID)
		} else {
			e.u32(boolFalseID)
		}
	case KindVector:
		e.u32(vectorID)
		return nil, e.vector(t, v, depth)
	case KindBareVector:
		return nil, e.vector(t, v, depth)
	case KindObject, KindAny, KindTypeVar, KindBareObject:
		o, ok := v.(*Object)
		if !ok || o == nil {
			return nil, typeErr(t, v)
		}
		c := e.s.ctorByName[o.Name]
		if c == nil {
			return nil, encodeErr("%s: no constructor %q", t, o.Name)
		}
		switch {
		case t.kind == KindObject && c.Result != t:
			return nil, encodeErr("%s is a %s, not a %s", c.Name, c.Result, t)
		case t.kind == KindBareObject && c != t.ctor:
			return nil, encodeErr("bare %s needs a %s, not a %s", t, t.ctor.Name, c.Name)
		case t.kind == KindBareObject:
			if o.ID != 0 && o.ID != c.ID {
				return nil, encodeErr("%s has the id %#08x, not %#08x", c.Name, c.ID, o.ID)
			}
			return e.body(c, o, depth)
		}
		return e.boxed(c, o, depth)
	case KindCall:
		switch x := v.(type) {
		case *Request:
			if x == nil {
				return nil, typeErr(t, v)
			}
			e.buf = append(e.buf, x.raw...)
			return x.result, nil
		case *Object:
			if x == nil {
				return nil, typeErr(t, v)
			}
			fn := e.s.fnByName[x.Name]
			if fn == nil {
				return nil, encodeErr("!%s: no function %q", t.name, x.Name)
			}
			return e.boxed(fn, x, depth)
		}
		return nil, typeErr(t, v)
	default:
		return nil, encodeErr("%s is not a value type", t)
	}
	return nil, nil
}

// boxed encodes a combinator's id and params; it returns the resolved result type of a function.
func (e *encoder) boxed(c *Combinator, o *Object, depth int) (*Type, error) {
	if o.ID != 0 && o.ID != c.ID {
		return nil, encodeErr("%s has the id %#08x, not %#08x", c.Name, c.ID, o.ID)
	}
	e.u32(c.ID)
	return e.body(c, o, depth)
}

func (e *encoder) vector(t *Type, v Value, depth int) error {
	if depth >= maxEncodeDepth {
		return encodeErr("nested deeper than %d", maxEncodeDepth)
	}
	switch x := v.(type) {
	case []Value:
		return encodeSlice(e, t, x, depth)
	case []int32:
		return encodeSlice(e, t, x, depth)
	case []int64:
		return encodeSlice(e, t, x, depth)
	case []int:
		return encodeSlice(e, t, x, depth)
	case []float64:
		return encodeSlice(e, t, x, depth)
	case []string:
		return encodeSlice(e, t, x, depth)
	case [][]byte:
		return encodeSlice(e, t, x, depth)
	case []bool:
		return encodeSlice(e, t, x, depth)
	case []*Object:
		return encodeSlice(e, t, x, depth)
	}
	return typeErr(t, v)
}

func encodeSlice[T any](e *encoder, t *Type, xs []T, depth int) error {
	if len(xs) > math.MaxInt32 {
		return encodeErr("%d elements do not fit a vector", len(xs))
	}
	e.u32(uint32(len(xs))) //nolint:gosec // G115: range-checked above
	for i, x := range xs {
		if _, err := e.value(t.elem, x, depth+1); err != nil {
			return withPath(err, "["+strconv.Itoa(i)+"]")
		}
	}
	return nil
}

// body encodes a combinator's params from o's fields, flags words computed. For a function it returns the result
// type, resolved through the !X argument for a generic one.
func (e *encoder) body(c *Combinator, o *Object, depth int) (*Type, error) {
	if depth >= maxEncodeDepth {
		return nil, encodeErr("nested deeper than %d", maxEncodeDepth)
	}
	var idxBuf [96]int
	idx := idxBuf[:0]
	if len(c.Params) > len(idxBuf) {
		idx = make([]int, 0, len(c.Params))
	}
	matched := 0
	for _, p := range c.Params {
		j := -1
		if p.Type.kind != KindFlags {
			j = findField(o.Fields, p.Name, matched)
		}
		if j >= 0 {
			matched++
		}
		idx = append(idx, j)
	}
	if matched != len(o.Fields) {
		return nil, unmatched(c, o, idx)
	}

	var wordsBuf [4]uint32
	words := wordsBuf[:]
	if c.flagWords > len(words) {
		words = make([]uint32, c.flagWords)
	}
	for i, p := range c.Params {
		if p.Flags == nil || idx[i] < 0 {
			continue
		}
		if p.Type.kind == KindTrue {
			set, ok := o.Fields[idx[i]].Value.(bool)
			if !ok {
				return nil, withPath(typeErr(p.Type, o.Fields[idx[i]].Value), "."+p.Name)
			}
			if !set {
				idx[i] = -1 // a false flag is an absent one
				continue
			}
		}
		words[p.Flags.slot] |= 1 << p.Bit
	}
	for i, p := range c.Params {
		switch {
		case p.Type.kind == KindFlags:
		case p.Flags == nil && idx[i] < 0:
			return nil, encodeErr("%s: missing field %s", c.Name, p.Name)
		case p.Flags != nil && (idx[i] >= 0) != (words[p.Flags.slot]&(1<<p.Bit) != 0):
			return nil, encodeErr("%s: %s shares the bit %s.%d with a field that is present; set both or neither",
				c.Name, p.Name, p.Flags.Name, p.Bit)
		}
	}

	result := c.Result
	for i, p := range c.Params {
		switch {
		case p.Type.kind == KindFlags:
			e.u32(words[p.slot])
		case idx[i] < 0 || p.Type.kind == KindTrue:
		default:
			sub, err := e.value(p.Type, o.Fields[idx[i]].Value, depth+1)
			if err != nil {
				return nil, withPath(err, "."+p.Name)
			}
			if p.Type.kind == KindCall && result.kind == KindTypeVar && p.Type.name == result.name && sub != nil {
				result = sub
			}
		}
	}
	return result, nil
}

// findField finds a field by name, trying the position it has when fields are in schema order first.
func findField(fields []Field, name string, hint int) int {
	if hint < len(fields) && fields[hint].Name == name {
		return hint
	}
	for i := range fields {
		if fields[i].Name == name {
			return i
		}
	}
	return -1
}

// unmatched explains which field of o is unknown or given twice.
func unmatched(c *Combinator, o *Object, idx []int) error {
	used := make(map[int]bool, len(idx))
	for _, j := range idx {
		if j >= 0 {
			used[j] = true
		}
	}
	for j, f := range o.Fields {
		if used[j] {
			continue
		}
		for _, p := range c.Params {
			if p.Name == f.Name && p.Type.kind != KindFlags {
				return encodeErr("%s: field %s is given twice", c.Name, f.Name)
			}
		}
		return encodeErr("%s has no field %q", c.Name, f.Name)
	}
	return encodeErr("%s: unmatched fields", c.Name)
}
