// Package tl is a generic, schema-driven codec for Telegram's binary TL (Type Language) serialization.
//
// The schema is data: [Parse] reads a TL schema text (for example TDLib's telegram_api.tl, embedded with its layer in
// package tdlib) into a [Schema]. The codec then encodes and decodes any constructor or function of that schema
// without generated code. Package tl knows TL, not Telegram: it has no network, session or MTProto logic.
//
// # Values
//
// A decoded or to-be-encoded value is a [Value], one of these Go types:
//
//	TL                    Go
//	int                   int32
//	long                  int64
//	double                float64
//	string                string (the raw bytes, no UTF-8 validation)
//	bytes                 []byte
//	Bool, flags.N?true    bool
//	int128, int256        Int128, Int256
//	Vector<T>, vector<T>  []Value
//	a constructor         *Object
//
// An [Object] lists its fields in schema order. An optional (flags.N?T) field that is absent is not in Object.Fields;
// a flags.N?true field is present only when true. The flags words (# fields) are never in Object.Fields: the encoder
// computes them from the fields that are present.
//
// On encode, callers may also pass a Go int where int or long is expected (range-checked), and typed slices
// ([]int32, []int64, []int, []float64, []string, [][]byte, []bool, []*Object) where a vector is expected.
//
// # Decoding untrusted input
//
// Decoding is bounded by [Limits]: nesting depth, number of decoded values and total bytes (decompressed gzip_packed
// included). Every length and vector count is checked against the bytes left before anything is allocated. Malformed
// input yields a *[DecodeError] wrapping one of the sentinel errors ([ErrTruncated], [ErrUnknownID], [ErrWrongType],
// [ErrMalformed], [ErrLimit]); it never panics.
//
// gzip_packed (0x3072cfa1) is accepted wherever a boxed value is expected: the packed bytes are decompressed under
// the byte limit and must hold exactly one value of the expected type.
//
// # Requests
//
// [Schema.Request] builds a function call, validated against the schema, that implements gotd's bin.Encoder.
// It knows the type of its result, also through generic wrappers such as invokeWithLayer(initConnection(…)).
// [Request.Response] gives the matching [Response], a bin.Decoder for gotd's mtproto.Conn.Invoke.
package tl
