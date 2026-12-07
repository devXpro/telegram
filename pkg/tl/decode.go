package tl

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"strconv"

	"github.com/gotd/td/bin"
)

// Decode decodes one value of the type expression typ (see [Schema.Type]) from b and advances b past it.
//
// The constructor of a boxed value must belong to typ, except for Object, which takes any constructor. gzip_packed
// is accepted wherever a boxed value is expected. On error b is left as it was.
func (s *Schema) Decode(b *bin.Buffer, typ string, l Limits) (Value, error) {
	t, err := s.Type(typ)
	if err != nil {
		return nil, err
	}
	return s.decode(b, t, l)
}

// DecodeRequest decodes one function call (an id and its arguments, nested calls included) from b and advances b
// past it. gzip_packed is accepted for the call. On error b is left as it was.
func (s *Schema) DecodeRequest(b *bin.Buffer, l Limits) (*Object, error) {
	d := newDecoder(s, b.Buf, l)
	o, err := d.call(0)
	if err != nil {
		return nil, finish(err)
	}
	b.Buf = d.buf
	return o, nil
}

func (s *Schema) decode(b *bin.Buffer, t *Type, l Limits) (Value, error) {
	d := newDecoder(s, b.Buf, l)
	v, err := d.value(t, 0)
	if err != nil {
		return nil, finish(err)
	}
	b.Buf = d.buf
	return v, nil
}

type decoder struct {
	s        *Schema
	buf      []byte
	budget   int     // bytes that may still be read
	nodes    int     // values that may still be produced
	maxDepth int     // objects, vectors and gzip_packed nested
	scratch  []Field // a stack of the fields of the objects being decoded
}

func newDecoder(s *Schema, buf []byte, l Limits) *decoder {
	l = l.withDefaults()
	return &decoder{s: s, buf: buf, budget: l.MaxBytes, nodes: l.MaxNodes, maxDepth: l.MaxDepth}
}

func (d *decoder) fail(err error, t *Type, format string, args ...any) error {
	e := &DecodeError{Err: err, Detail: fmt.Sprintf(format, args...)}
	if t != nil {
		e.Type = t.String()
	}
	return e
}

// take consumes n bytes, checked against the input left and the byte budget before anything else happens.
func (d *decoder) take(n int, t *Type) ([]byte, error) {
	if n > len(d.buf) {
		return nil, d.fail(ErrTruncated, t, "need %d bytes, %d left", n, len(d.buf))
	}
	if n > d.budget {
		return nil, d.fail(ErrLimit, t, "the byte limit is reached")
	}
	b := d.buf[:n:n]
	d.buf = d.buf[n:]
	d.budget -= n
	return b, nil
}

func (d *decoder) u32(t *Type) (uint32, error) {
	b, err := d.take(4, t)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(b), nil
}

// str reads the payload of a string or bytes value, without copying it.
func (d *decoder) str(t *Type) ([]byte, error) {
	if len(d.buf) == 0 {
		return nil, d.fail(ErrTruncated, t, "need a length, 0 bytes left")
	}
	var n, head int
	switch first := d.buf[0]; {
	case first <= 253:
		n, head = int(first), 1
	case first == 254:
		if len(d.buf) < 4 {
			return nil, d.fail(ErrTruncated, t, "need a 4-byte length, %d bytes left", len(d.buf))
		}
		n, head = int(d.buf[1])|int(d.buf[2])<<8|int(d.buf[3])<<16, 4
	default:
		return nil, d.fail(ErrMalformed, t, "bad length marker 0xff")
	}
	raw, err := d.take((head+n+3)&^3, t)
	if err != nil {
		return nil, err
	}
	return raw[head : head+n], nil
}

// node accounts one decoded value.
func (d *decoder) node(t *Type) error {
	if d.nodes <= 0 {
		return d.fail(ErrLimit, t, "the value limit is reached")
	}
	d.nodes--
	return nil
}

func (d *decoder) enter(t *Type, depth int) error {
	if depth >= d.maxDepth {
		return d.fail(ErrLimit, t, "nested deeper than %d", d.maxDepth)
	}
	return nil
}

func (d *decoder) value(t *Type, depth int) (Value, error) {
	if err := d.node(t); err != nil {
		return nil, err
	}
	switch t.kind {
	case KindInt:
		v, err := d.u32(t)
		return int32(v), err //nolint:gosec // G115: the bits of a TL int
	case KindLong, KindDouble:
		b, err := d.take(8, t)
		if err != nil {
			return nil, err
		}
		v := binary.LittleEndian.Uint64(b)
		if t.kind == KindDouble {
			return math.Float64frombits(v), nil
		}
		return int64(v), nil //nolint:gosec // G115: the bits of a TL long
	case KindString:
		b, err := d.str(t)
		if err != nil {
			return nil, err
		}
		return string(b), nil
	case KindBytes:
		b, err := d.str(t)
		if err != nil {
			return nil, err
		}
		return append([]byte{}, b...), nil
	case KindInt128:
		b, err := d.take(16, t)
		if err != nil {
			return nil, err
		}
		return Int128(b), nil
	case KindInt256:
		b, err := d.take(32, t)
		if err != nil {
			return nil, err
		}
		return Int256(b), nil
	case KindBareVector:
		return d.vector(t, depth)
	case KindBareObject:
		return d.body(t.ctor, t, depth)
	case KindCall:
		return d.call(depth)
	case KindBool, KindVector, KindObject, KindAny, KindTypeVar:
		return d.boxed(t, depth)
	}
	return nil, d.fail(ErrMalformed, t, "%s is not a value type", t.kind)
}

// boxed decodes a value that starts with a constructor id: a Bool, a Vector or an object.
func (d *decoder) boxed(t *Type, depth int) (Value, error) {
	id, err := d.u32(t)
	if err != nil {
		return nil, err
	}
	if id == gzipPackedID {
		return d.gzip(t, depth, func(depth int) (Value, error) { return d.boxed(t, depth) })
	}
	switch t.kind {
	case KindBool:
		switch id {
		case boolTrueID:
			return true, nil
		case boolFalseID:
			return false, nil
		}
		return nil, d.badID(id, t)
	case KindVector:
		if id != vectorID {
			return nil, d.badID(id, t)
		}
		return d.vector(t, depth)
	}
	c := d.s.ctorByID[id]
	if c == nil {
		return nil, d.badID(id, t)
	}
	if t.kind == KindObject && c.Result != t {
		return nil, d.badID(id, t)
	}
	return d.body(c, t, depth)
}

func (d *decoder) badID(id uint32, t *Type) error {
	e := &DecodeError{Err: ErrUnknownID, Type: t.String(), ID: id}
	if c := d.s.ctorByID[id]; c != nil {
		e.Err, e.Detail = ErrWrongType, c.Name+" is a "+c.Result.String()
	} else if id == vectorID {
		e.Err, e.Detail = ErrWrongType, "a vector"
	}
	return e
}

// call decodes a function call: a function id (or gzip_packed) and the arguments.
func (d *decoder) call(depth int) (*Object, error) {
	id, err := d.u32(nil)
	if err != nil {
		return nil, err
	}
	if id == gzipPackedID {
		v, err := d.gzip(nil, depth, func(depth int) (Value, error) { return d.call(depth) })
		if err != nil {
			return nil, err
		}
		return v.(*Object), nil
	}
	fn := d.s.fnByID[id]
	if fn == nil {
		return nil, &DecodeError{Err: ErrUnknownID, Type: "function", ID: id}
	}
	o, err := d.body(fn, nil, depth)
	if err != nil {
		return nil, err
	}
	return o.(*Object), nil
}

// gzip decompresses a gzip_packed payload under the byte budget and decodes exactly one value from it.
func (d *decoder) gzip(t *Type, depth int, inner func(depth int) (Value, error)) (Value, error) {
	if err := d.enter(t, depth); err != nil {
		return nil, err
	}
	packed, err := d.str(t)
	if err != nil {
		return nil, err
	}
	// Two passes. The first one only counts the inflated bytes, up to one byte more than the budget allows (that
	// byte proves the payload is too big), so a bomb is refused before anything sized by it is allocated; it also
	// checks the gzip trailer. The second one inflates into a buffer of exactly that size. The inflated bytes are
	// charged to the budget as the inner value reads them.
	zr, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return nil, d.fail(ErrMalformed, t, "gzip_packed: %v", err)
	}
	n, err := io.Copy(io.Discard, io.LimitReader(zr, int64(d.budget)+1))
	if err != nil {
		return nil, d.fail(ErrMalformed, t, "gzip_packed: %v", err)
	}
	if n > int64(d.budget) {
		return nil, d.fail(ErrLimit, t, "gzip_packed expands beyond the byte limit")
	}
	if err := zr.Reset(bytes.NewReader(packed)); err != nil {
		return nil, d.fail(ErrMalformed, t, "gzip_packed: %v", err)
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(zr, data); err != nil {
		return nil, d.fail(ErrMalformed, t, "gzip_packed: %v", err)
	}
	saved := d.buf
	d.buf = data
	v, err := inner(depth + 1)
	left := len(d.buf)
	d.buf = saved
	if err != nil {
		return nil, err
	}
	if left != 0 {
		return nil, d.fail(ErrMalformed, t, "%d bytes after the value in gzip_packed", left)
	}
	return v, nil
}

// vector decodes a vector's count and elements (the boxed vector id is already read).
func (d *decoder) vector(t *Type, depth int) (Value, error) {
	if err := d.enter(t, depth); err != nil {
		return nil, err
	}
	raw, err := d.u32(t)
	if err != nil {
		return nil, err
	}
	n := int(int32(raw)) //nolint:gosec // G115: the count is a signed TL int
	elem := t.elem
	// Every element takes at least elem.min > 0 bytes (the parser refuses vectors of elements that take none), so
	// the count is checked against the bytes left, and against the values left, before the slice is made.
	switch {
	case n < 0:
		return nil, d.fail(ErrMalformed, t, "negative vector count %d", n)
	case n > len(d.buf)/max(elem.min, 1):
		return nil, d.fail(ErrTruncated, t, "a vector of %d elements needs at least %d bytes, %d left", n,
			n*elem.min, len(d.buf))
	case n > d.nodes:
		return nil, d.fail(ErrLimit, t, "a vector of %d elements is beyond the value limit", n)
	}
	vals := make([]Value, n)
	for i := range vals {
		v, err := d.value(elem, depth+1)
		if err != nil {
			return nil, withPath(err, "["+strconv.Itoa(i)+"]")
		}
		vals[i] = v
	}
	return vals, nil
}

// body decodes the params of a combinator (its id is already read) into an object.
func (d *decoder) body(c *Combinator, t *Type, depth int) (Value, error) {
	if err := d.enter(t, depth); err != nil {
		return nil, err
	}
	var wordsBuf [4]uint32
	words := wordsBuf[:]
	if c.flagWords > len(words) {
		words = make([]uint32, c.flagWords)
	}
	start := len(d.scratch)
	for _, p := range c.Params {
		var v Value
		switch {
		case p.Type.kind == KindFlags:
			w, err := d.u32(p.Type)
			if err != nil {
				return nil, withPath(err, "."+p.Name)
			}
			words[p.slot] = w
			continue
		case p.Flags != nil && words[p.Flags.slot]&(1<<p.Bit) == 0:
			continue
		case p.Type.kind == KindTrue:
			if err := d.node(p.Type); err != nil {
				return nil, withPath(err, "."+p.Name)
			}
			v = true
		default:
			var err error
			if v, err = d.value(p.Type, depth+1); err != nil {
				return nil, withPath(err, "."+p.Name)
			}
		}
		d.scratch = append(d.scratch, Field{Name: p.Name, Value: v})
	}
	o := &Object{Name: c.Name, ID: c.ID}
	if n := len(d.scratch) - start; n > 0 {
		o.Fields = make([]Field, n)
		copy(o.Fields, d.scratch[start:])
		clear(d.scratch[start:])
		d.scratch = d.scratch[:start]
	}
	return o, nil
}
