package tl

import (
	"fmt"

	"github.com/gotd/td/bin"
)

// Request is a function call, encoded and validated once. It implements gotd's bin.Encoder (and the TypeID method
// gotd's mtproto uses for logs), so it can be passed to mtproto.Conn.Invoke; encoding it again, for a resend, gives
// the same bytes. A Request is immutable and safe for concurrent use.
type Request struct {
	s      *Schema
	method *Combinator
	raw    []byte
	result *Type
}

// Request builds a call of the named function with its arguments, checked against the schema like [Schema.Encode].
// A !X argument (the query of invokeWithLayer, initConnection, …) takes a nested *Request (or a *Object of a
// function); the call's result type is then the nested call's, so
// invokeWithLayer(234, initConnection(…, help.getConfig())) has the result type Config.
func (s *Schema) Request(method string, args ...Field) (*Request, error) {
	fn := s.fnByName[method]
	if fn == nil {
		return nil, fmt.Errorf("tl: no function %q", method)
	}
	e := encoder{s: s}
	result, err := e.boxed(fn, &Object{Name: method, Fields: args}, 0)
	if err != nil {
		return nil, finish(err)
	}
	return &Request{s: s, method: fn, raw: e.buf, result: result}, nil
}

// Encode appends the call to b. It implements bin.Encoder.
func (r *Request) Encode(b *bin.Buffer) error {
	if r == nil {
		return fmt.Errorf("tl: encode a nil request")
	}
	b.Put(r.raw)
	return nil
}

// TypeID returns the id of the called function (of the outermost one for a wrapped call).
func (r *Request) TypeID() uint32 { return r.method.ID }

// Method returns the name of the called function (of the outermost one for a wrapped call).
func (r *Request) Method() string { return r.method.Name }

// Result returns the type of the call's result.
func (r *Request) Result() *Type { return r.result }

// Response returns a decoder for the call's result.
func (r *Request) Response(l Limits) *Response {
	return &Response{s: r.s, typ: r.result, limits: l}
}

// Response decodes a call's result. It implements gotd's bin.Decoder, so it can be passed to mtproto.Conn.Invoke.
type Response struct {
	// Value is the decoded result, set by Decode.
	Value Value

	s      *Schema
	typ    *Type
	limits Limits
}

// Response returns a decoder for a result of the type expression typ (see [Schema.Type]) under the limits l.
func (s *Schema) Response(typ string, l Limits) (*Response, error) {
	t, err := s.Type(typ)
	if err != nil {
		return nil, err
	}
	return &Response{s: s, typ: t, limits: l}, nil
}

// Type returns the expected type.
func (r *Response) Type() *Type { return r.typ }

// Decode decodes the result from b, which must hold exactly one value of the expected type: trailing bytes are an
// error. It implements bin.Decoder.
func (r *Response) Decode(b *bin.Buffer) error {
	v, err := r.s.decode(b, r.typ, r.limits)
	if err != nil {
		return err
	}
	if n := b.Len(); n != 0 {
		return &DecodeError{Err: ErrMalformed, Type: r.typ.String(), Detail: fmt.Sprintf("%d bytes after the result", n)}
	}
	r.Value = v
	return nil
}

// Object returns the decoded result as an object; false if it is not one (a Bool, a vector, or nothing yet).
func (r *Response) Object() (*Object, bool) {
	o, ok := r.Value.(*Object)
	return o, ok && o != nil
}
