package tl

import (
	"errors"
	"fmt"
	"strings"
)

// Decode errors: a *DecodeError wraps one of them (use errors.Is).
var (
	// ErrTruncated: the input ends before the value does.
	ErrTruncated = errors.New("truncated input")
	// ErrUnknownID: a constructor id the schema does not have.
	ErrUnknownID = errors.New("unknown constructor id")
	// ErrWrongType: a constructor of another type than the expected one.
	ErrWrongType = errors.New("constructor of an unexpected type")
	// ErrMalformed: a negative count, a bad length marker, bad gzip data, trailing bytes, …
	ErrMalformed = errors.New("malformed input")
	// ErrLimit: the input goes beyond the decode [Limits].
	ErrLimit = errors.New("decode limit exceeded")
)

// DecodeError describes where and why a decode failed. It never holds decoded content.
type DecodeError struct {
	Err  error  // ErrTruncated, ErrUnknownID, ErrWrongType, ErrMalformed or ErrLimit
	Type string // the type that was being decoded, for example "MessageMedia"
	Path string // the fields and indexes from the top value down, for example ".messages[3].media"
	ID   uint32 // the constructor id read, for ErrUnknownID and ErrWrongType
	// Detail is a short explanation, for example "a vector of 1000 elements needs at least 4000 bytes, 12 left".
	Detail string

	segs []string // path segments, innermost first, while the error goes up
}

func (e *DecodeError) Error() string {
	var sb strings.Builder
	sb.WriteString("tl: decode")
	if e.Path != "" {
		sb.WriteString(" at " + e.Path)
	}
	if e.Type != "" {
		sb.WriteString(" (" + e.Type + ")")
	}
	sb.WriteString(": " + e.Err.Error())
	if errors.Is(e.Err, ErrUnknownID) || errors.Is(e.Err, ErrWrongType) {
		fmt.Fprintf(&sb, " %#08x", e.ID)
	}
	if e.Detail != "" {
		sb.WriteString(": " + e.Detail)
	}
	return sb.String()
}

// Unwrap returns the sentinel error.
func (e *DecodeError) Unwrap() error { return e.Err }

// EncodeError describes why a value does not fit the schema. Values are never quoted, only their Go types.
type EncodeError struct {
	Path   string // the fields and indexes from the top object down, for example ".peer"
	Reason string

	segs []string
}

func (e *EncodeError) Error() string {
	if e.Path == "" {
		return "tl: encode: " + e.Reason
	}
	return "tl: encode " + e.Path + ": " + e.Reason
}

// withPath prepends a path segment (".name" or "[i]") to a decode or encode error on its way up.
func withPath(err error, seg string) error {
	switch e := err.(type) { //nolint:errorlint // only our own unwrapped errors carry a path
	case *DecodeError:
		e.segs = append(e.segs, seg)
	case *EncodeError:
		e.segs = append(e.segs, seg)
	}
	return err
}

func joinPath(segs []string) string {
	var sb strings.Builder
	for i := len(segs) - 1; i >= 0; i-- {
		sb.WriteString(segs[i])
	}
	return sb.String()
}

// finish turns the collected segments into Path.
func finish(err error) error {
	switch e := err.(type) { //nolint:errorlint // only our own unwrapped errors carry a path
	case *DecodeError:
		e.Path, e.segs = joinPath(e.segs), nil
	case *EncodeError:
		e.Path, e.segs = joinPath(e.segs), nil
	}
	return err
}

func encodeErr(format string, args ...any) error {
	return &EncodeError{Reason: fmt.Sprintf(format, args...)}
}
