package tl

import (
	"fmt"
	"strings"
)

// Kind is the wire shape of a TL type.
type Kind uint8

// The kinds of TL types.
const (
	KindInt        Kind = iota + 1 // int: int32, 4 bytes
	KindLong                       // long: int64, 8 bytes
	KindDouble                     // double: float64, 8 bytes
	KindString                     // string: string, length-prefixed and padded
	KindBytes                      // bytes: []byte, as string
	KindInt128                     // int128: Int128, 16 bytes
	KindInt256                     // int256: Int256, 32 bytes
	KindFlags                      // #: a flags word; computed on encode, never in Object.Fields
	KindTrue                       // true in flags.N?true: bool, nothing on the wire
	KindBool                       // Bool: bool, boxed as boolTrue or boolFalse
	KindVector                     // Vector<T>: []Value, boxed (vector id, count, elements)
	KindBareVector                 // vector<T>: []Value, bare (count, elements)
	KindObject                     // a boxed type: *Object of one of the type's constructors (id, then fields)
	KindBareObject                 // a bare constructor (lowercase name or %Type): *Object of that constructor, no id
	KindAny                        // Object: *Object of any constructor, boxed
	KindTypeVar                    // X, the result of a generic function: resolved through its !X argument
	KindCall                       // !X: a nested function call, *Request or *Object of a function
)

var kindNames = [...]string{
	KindInt: "int", KindLong: "long", KindDouble: "double", KindString: "string", KindBytes: "bytes",
	KindInt128: "int128", KindInt256: "int256", KindFlags: "#", KindTrue: "true", KindBool: "Bool",
	KindVector: "Vector", KindBareVector: "vector", KindObject: "object", KindBareObject: "bare object",
	KindAny: "Object", KindTypeVar: "type variable", KindCall: "call",
}

// String returns a short name of the kind.
func (k Kind) String() string {
	if int(k) < len(kindNames) && kindNames[k] != "" {
		return kindNames[k]
	}
	return fmt.Sprintf("Kind(%d)", uint8(k))
}

// Type is a resolved TL type expression. Types are immutable and shared within a schema.
type Type struct {
	kind  Kind
	name  string        // primitive name, boxed type name, constructor name or type variable
	elem  *Type         // KindVector, KindBareVector
	ctors []*Combinator // KindObject, KindBool: the type's constructors in schema order
	ctor  *Combinator   // KindBareObject
	min   int           // minimal size on the wire, in bytes
}

// Shared primitive types.
var (
	typeInt    = &Type{kind: KindInt, name: "int", min: 4}
	typeLong   = &Type{kind: KindLong, name: "long", min: 8}
	typeDouble = &Type{kind: KindDouble, name: "double", min: 8}
	typeString = &Type{kind: KindString, name: "string", min: 4}
	typeBytes  = &Type{kind: KindBytes, name: "bytes", min: 4}
	typeInt128 = &Type{kind: KindInt128, name: "int128", min: 16}
	typeInt256 = &Type{kind: KindInt256, name: "int256", min: 32}
	typeFlags  = &Type{kind: KindFlags, name: "#", min: 4}
	typeTrue   = &Type{kind: KindTrue, name: "true"}
	typeAny    = &Type{kind: KindAny, name: "Object", min: 4}
)

var primitives = map[string]*Type{
	"int": typeInt, "long": typeLong, "double": typeDouble, "string": typeString, "bytes": typeBytes,
	"int128": typeInt128, "int256": typeInt256,
}

// Kind returns the type's kind.
func (t *Type) Kind() Kind { return t.kind }

// Name returns the primitive name ("int"), the boxed type name ("messages.Messages", "Bool"), the bare constructor
// name ("message"), or the type variable ("X") of a KindTypeVar or KindCall type. Vectors have no name.
func (t *Type) Name() string { return t.name }

// Elem returns the element type of a vector, nil otherwise.
func (t *Type) Elem() *Type { return t.elem }

// Constructors returns the constructors of a boxed type (KindObject, KindBool) in schema order, nil otherwise.
// The slice must not be modified.
func (t *Type) Constructors() []*Combinator { return t.ctors }

// Constructor returns the constructor of a bare type (KindBareObject), nil otherwise.
func (t *Type) Constructor() *Combinator { return t.ctor }

// String returns the type in TL syntax, for example "Vector<User>" or "!X".
func (t *Type) String() string {
	switch t.kind {
	case KindVector:
		return "Vector<" + t.elem.String() + ">"
	case KindBareVector:
		return "vector<" + t.elem.String() + ">"
	case KindCall:
		return "!" + t.name
	}
	return t.name
}

// Combinator is a constructor or a function of a schema. Combinators are immutable: the fields must not be modified.
type Combinator struct {
	Name     string   // "message", "messages.getHistory"
	ID       uint32   // the TL id: explicit in the schema, or the CRC32 of the normalized declaration
	Params   []*Param // in schema order, flags words included
	Result   *Type    // a constructor's boxed type, or a function's result type
	Function bool     // declared under ---functions---

	line     int      // source line, for messages
	typeVars []string // {X:Type}

	flagWords int // number of # params
}

// Param is a parameter of a combinator.
type Param struct {
	Name string
	Type *Type
	// Flags is the # param this param depends on (flags.N?T), nil if the param is always present.
	Flags *Param
	// Bit is N in flags.N?T.
	Bit uint

	index    int    // position in Combinator.Params
	slot     int    // for # params: index among the combinator's # params
	typeText string // the type as written, for the CRC32 of the declaration
}

// Optional reports whether the param depends on a flags bit (flags.N?T).
func (p *Param) Optional() bool { return p.Flags != nil }

// String returns the param in TL syntax, for example "reply_to:flags.3?MessageReplyHeader".
func (p *Param) String() string { return p.Name + ":" + p.typeText }

// String returns the declaration in TL syntax, with the id and without the generic {X:Type} part.
func (c *Combinator) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s#%08x", c.Name, c.ID)
	for _, p := range c.Params {
		sb.WriteByte(' ')
		sb.WriteString(p.String())
	}
	sb.WriteString(" = ")
	sb.WriteString(c.Result.String())
	return sb.String()
}

// Schema is a parsed TL schema. It is immutable and safe for concurrent use.
type Schema struct {
	constructors []*Combinator
	functions    []*Combinator
	ctorByID     map[uint32]*Combinator
	ctorByName   map[string]*Combinator
	fnByID       map[uint32]*Combinator
	fnByName     map[string]*Combinator
	types        map[string]*Type      // boxed types by name, Bool included
	typeOrder    []*Type               // boxed types in order of first declaration
	bare         map[*Combinator]*Type // every constructor's bare form
	vectors      map[*Type]*Type       // Vector<T> by T
	bareVectors  map[*Type]*Type       // vector<T> by T
}

// Constructors returns the schema's constructors in schema order.
func (s *Schema) Constructors() []*Combinator { return append([]*Combinator(nil), s.constructors...) }

// Functions returns the schema's functions in schema order. When two functions share an id, both are listed; the id
// resolves to the one declared later (see [Schema.FunctionByID]).
func (s *Schema) Functions() []*Combinator { return append([]*Combinator(nil), s.functions...) }

// Types returns the schema's boxed types (Bool included) in order of first declaration.
func (s *Schema) Types() []*Type { return append([]*Type(nil), s.typeOrder...) }

// Constructor returns the constructor with the given name, nil if there is none.
func (s *Schema) Constructor(name string) *Combinator { return s.ctorByName[name] }

// ConstructorByID returns the constructor with the given id, nil if there is none.
func (s *Schema) ConstructorByID(id uint32) *Combinator { return s.ctorByID[id] }

// Function returns the function with the given name, nil if there is none.
func (s *Schema) Function(name string) *Combinator { return s.fnByName[name] }

// FunctionByID returns the function with the given id, nil if there is none. TDLib declares a few "…Prefix" helper
// functions with the ids of the generic invokeWith… calls; an id declared twice resolves to the later declaration.
// Encoding such a helper by name writes what TDLib uses it for, the head of the generic call without its query, so it
// is not a call of its own and does not decode as one.
func (s *Schema) FunctionByID(id uint32) *Combinator { return s.fnByID[id] }

// Type resolves a type expression: a boxed type ("messages.Messages", "Bool", "Object"), a vector ("Vector<long>",
// "Vector<User>", "vector<int>"), a primitive ("int", "bytes"), a bare constructor ("message") or the bare form of a
// single-constructor type ("%Message").
func (s *Schema) Type(expr string) (*Type, error) {
	if t, ok := s.types[expr]; ok {
		return t, nil
	}
	lx := newLexer([]byte(expr))
	p := &parser{lx: lx}
	if err := p.next(); err != nil {
		return nil, err
	}
	rt, err := p.parseType(0)
	if err != nil {
		return nil, err
	}
	if p.tok.kind != tokEOF {
		return nil, fmt.Errorf("tl: type %q: unexpected %s", expr, p.tok)
	}
	t, err := s.resolve(rt, nil)
	if err != nil {
		return nil, fmt.Errorf("tl: type %q: %w", expr, err)
	}
	switch t.kind {
	case KindFlags, KindTrue, KindCall, KindTypeVar:
		return nil, fmt.Errorf("tl: type %q: not a value type", expr)
	}
	if err := checkElems(t); err != nil {
		return nil, fmt.Errorf("tl: type %q: %w", expr, err)
	}
	return t, nil
}

// Wire ids the codec knows without a schema.
const (
	vectorID     = 0x1cb5c415 // vector#1cb5c415 {t:Type} # [ t ] = Vector t
	boolTrueID   = 0x997275b5 // boolTrue#997275b5 = Bool
	boolFalseID  = 0xbc799737 // boolFalse#bc799737 = Bool
	gzipPackedID = 0x3072cfa1 // gzip_packed#3072cfa1 packed_data:bytes = Object
)
