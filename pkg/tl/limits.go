package tl

// Limits bound the decoding of untrusted input. A zero or negative field takes its value from [DefaultLimits].
type Limits struct {
	// MaxDepth is how deep objects, vectors and gzip_packed may nest.
	MaxDepth int
	// MaxNodes is how many values a decode may produce: objects, fields and vector elements each count.
	MaxNodes int
	// MaxBytes is how many bytes a decode may read, the bytes of decompressed gzip_packed included. Decompression
	// stops as soon as it would exceed what is left.
	MaxBytes int
}

// DefaultLimits are the limits for a zero [Limits]: depth 64, 1<<20 values, 32 MiB.
var DefaultLimits = Limits{MaxDepth: 64, MaxNodes: 1 << 20, MaxBytes: 32 << 20}

func (l Limits) withDefaults() Limits {
	if l.MaxDepth <= 0 {
		l.MaxDepth = DefaultLimits.MaxDepth
	}
	if l.MaxNodes <= 0 {
		l.MaxNodes = DefaultLimits.MaxNodes
	}
	if l.MaxBytes <= 0 {
		l.MaxBytes = DefaultLimits.MaxBytes
	}
	return l
}
