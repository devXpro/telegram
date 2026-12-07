package tl

import "github.com/gotd/td/bin"

// Value is a TL value: int32, int64, float64, string, []byte, bool, Int128, Int256, *Object or []Value
// (see the package documentation for the mapping and for what the encoder also accepts).
type Value = any

// Int128 is a TL int128: 16 bytes as they are on the wire.
type Int128 = bin.Int128

// Int256 is a TL int256: 32 bytes as they are on the wire.
type Int256 = bin.Int256

// Field is a named value of an [Object].
type Field struct {
	Name  string
	Value Value
}

// Object is a constructor (or a function call) with its fields.
//
// Decoded objects list their fields in schema order and leave out absent optional fields; a flags.N?true field is
// present only when true. The # flags words are never in Fields. For encoding, Fields may be in any order; ID may be
// left zero (it is taken from the schema by Name) and, if set, must match.
type Object struct {
	Name   string
	ID     uint32
	Fields []Field
}

// Obj returns an object for encoding: a constructor or a function by name, with its fields.
func Obj(name string, fields ...Field) *Object {
	return &Object{Name: name, Fields: fields}
}

// F returns a field for [Obj] and [Schema.Request].
func F(name string, v Value) Field {
	return Field{Name: name, Value: v}
}

// Is reports whether o is a non-nil object of the named constructor.
func (o *Object) Is(name string) bool { return o != nil && o.Name == name }

// Has reports whether the field is present.
func (o *Object) Has(name string) bool {
	_, ok := o.Get(name)
	return ok
}

// Get returns a field's value; false if o is nil or the field is absent.
func (o *Object) Get(name string) (Value, bool) {
	if o == nil {
		return nil, false
	}
	for i := range o.Fields {
		if o.Fields[i].Name == name {
			return o.Fields[i].Value, true
		}
	}
	return nil, false
}

func get[T any](o *Object, name string) (T, bool) {
	v, ok := o.Get(name)
	if !ok {
		var zero T
		return zero, false
	}
	t, ok := v.(T)
	return t, ok
}

// Int returns an int field; zero and false on a miss or another type.
func (o *Object) Int(name string) (int32, bool) { return get[int32](o, name) }

// Long returns a long field; zero and false on a miss or another type.
func (o *Object) Long(name string) (int64, bool) { return get[int64](o, name) }

// Double returns a double field; zero and false on a miss or another type.
func (o *Object) Double(name string) (float64, bool) { return get[float64](o, name) }

// Str returns a string field; "" and false on a miss or another type.
func (o *Object) Str(name string) (string, bool) { return get[string](o, name) }

// Bytes returns a bytes field (not a copy); nil and false on a miss or another type.
func (o *Object) Bytes(name string) ([]byte, bool) { return get[[]byte](o, name) }

// Bool returns a Bool or flags.N?true field; false and false on a miss or another type. An absent flags.N?true field
// means false: the miss is reported, the zero value is right.
func (o *Object) Bool(name string) (bool, bool) { return get[bool](o, name) }

// Int128 returns an int128 field; zero and false on a miss or another type.
func (o *Object) Int128(name string) (Int128, bool) { return get[Int128](o, name) }

// Int256 returns an int256 field; zero and false on a miss or another type.
func (o *Object) Int256(name string) (Int256, bool) { return get[Int256](o, name) }

// Obj returns an object field; nil and false on a miss or another type.
func (o *Object) Obj(name string) (*Object, bool) {
	v, ok := get[*Object](o, name)
	return v, ok && v != nil
}

// List returns a vector field; nil and false on a miss or another type.
func (o *Object) List(name string) ([]Value, bool) { return get[[]Value](o, name) }
