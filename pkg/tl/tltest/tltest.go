// Package tltest helps test code built on package tl: a deterministic generator of random values for any
// constructor or function of a schema, and a deep equality for decoded values.
package tltest

import (
	"errors"
	"fmt"
	"math"
	"math/rand/v2"

	"github.com/devXpro/telegram/pkg/tl"
)

// Options tune a [Generator].
type Options struct {
	// MaxDepth is the nesting (objects and vectors) values aim to stay within; default 6. Where a required field
	// cannot fit, the generator takes the type's shallowest constructor, so a value may go deeper than MaxDepth only
	// as far as the schema forces it.
	MaxDepth int
	// MaxVector is the longest vector made; default 3.
	MaxVector int
	// Allow limits the constructors and functions values are built from; nil allows all.
	Allow func(*tl.Combinator) bool
}

// ErrUnbuildable is returned for a combinator that has no finite value under Options.Allow.
var ErrUnbuildable = errors.New("tltest: no finite value under the allowed constructors")

const inf = math.MaxInt32

// Generator makes random values. The same schema, seed and options give the same values.
// A Generator is not safe for concurrent use.
type Generator struct {
	s       *tl.Schema
	r       *rand.Rand
	opt     Options
	allowed map[*tl.Combinator]bool
	height  map[*tl.Combinator]int // the shallowest nesting a value of the combinator needs
	typeH   map[*tl.Type]int       // typeHeight, cached once the heights are final
	funcs   []*tl.Combinator       // allowed functions, for !X arguments
	ctors   []*tl.Combinator       // allowed constructors, for Object
}

// New returns a generator for the schema, seeded with seed.
func New(s *tl.Schema, seed uint64, opt Options) *Generator {
	if opt.MaxDepth <= 0 {
		opt.MaxDepth = 6
	}
	if opt.MaxVector <= 0 {
		opt.MaxVector = 3
	}
	g := &Generator{
		s:       s,
		r:       rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)), //nolint:gosec // G404: test data, not secrets
		opt:     opt,
		allowed: map[*tl.Combinator]bool{},
		height:  map[*tl.Combinator]int{},
	}
	all := append(s.Constructors(), s.Functions()...)
	for _, c := range all {
		if opt.Allow == nil || opt.Allow(c) {
			g.allowed[c] = true
			if c.Function {
				// A function whose id resolves to a later one (TDLib's …Prefix helpers) encodes as the head of that
				// one, not as a call of its own: never the argument of a !X param.
				if s.FunctionByID(c.ID) == c {
					g.funcs = append(g.funcs, c)
				}
			} else {
				g.ctors = append(g.ctors, c)
			}
		}
		g.height[c] = inf
	}
	// The fixed point of the heights: a combinator needs one level more than its deepest required param.
	for changed := true; changed; {
		changed = false
		for _, c := range all {
			if !g.allowed[c] {
				continue
			}
			if h := g.combHeight(c); h < g.height[c] {
				g.height[c], changed = h, true
			}
		}
	}
	g.typeH = map[*tl.Type]int{}
	return g
}

// Seed reseeds the generator.
func (g *Generator) Seed(seed uint64) {
	g.r = rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)) //nolint:gosec // G404: test data, not secrets
}

// Height returns the shallowest nesting a value of c needs under Options.Allow; false if c cannot be built.
func (g *Generator) Height(c *tl.Combinator) (int, bool) {
	h := g.height[c]
	return h, h < inf
}

func (g *Generator) combHeight(c *tl.Combinator) int {
	h := 0
	for _, p := range c.Params {
		if p.Optional() {
			continue
		}
		ph := g.typeHeight(p.Type)
		if ph >= inf {
			return inf
		}
		h = max(h, ph)
	}
	return h + 1
}

// typeHeight is the shallowest nesting a value of t needs, with the current heights.
func (g *Generator) typeHeight(t *tl.Type) int {
	if g.typeH == nil {
		return g.typeHeightNow(t)
	}
	h, ok := g.typeH[t]
	if !ok {
		h = g.typeHeightNow(t)
		g.typeH[t] = h
	}
	return h
}

func (g *Generator) typeHeightNow(t *tl.Type) int {
	switch t.Kind() {
	case tl.KindVector, tl.KindBareVector:
		return 1 // an empty vector
	case tl.KindObject:
		return g.minHeight(t.Constructors())
	case tl.KindBareObject:
		if !g.allowed[t.Constructor()] {
			return inf
		}
		return g.height[t.Constructor()]
	case tl.KindAny, tl.KindTypeVar:
		return g.minHeight(g.ctors)
	case tl.KindCall:
		return g.minHeight(g.funcs)
	}
	return 0 // primitives, Bool, true, #
}

func (g *Generator) minHeight(cs []*tl.Combinator) int {
	h := inf
	for _, c := range cs {
		if g.allowed[c] {
			h = min(h, g.height[c])
		}
	}
	return h
}

// Object returns a random object of the constructor or function c.
func (g *Generator) Object(c *tl.Combinator) (*tl.Object, error) {
	if h := g.height[c]; h >= inf || !g.allowed[c] {
		return nil, fmt.Errorf("%w: %s", ErrUnbuildable, c.Name)
	}
	return g.object(c, 0), nil
}

// Value returns a random value of the type t.
func (g *Generator) Value(t *tl.Type) (tl.Value, error) {
	if g.typeHeight(t) >= inf {
		return nil, fmt.Errorf("%w: %s", ErrUnbuildable, t)
	}
	return g.value(t, 0), nil
}

// pick chooses a constructor of cs for a value at the given depth: a random one that fits, else the shallowest.
func (g *Generator) pick(cs []*tl.Combinator, depth int) *tl.Combinator {
	var fit []*tl.Combinator
	var shallow *tl.Combinator
	for _, c := range cs {
		if !g.allowed[c] || g.height[c] >= inf {
			continue
		}
		if depth+g.height[c] <= g.opt.MaxDepth {
			fit = append(fit, c)
		}
		if shallow == nil || g.height[c] < g.height[shallow] {
			shallow = c
		}
	}
	if len(fit) > 0 {
		return fit[g.r.IntN(len(fit))]
	}
	return shallow
}

func (g *Generator) object(c *tl.Combinator, depth int) *tl.Object {
	o := &tl.Object{Name: c.Name, ID: c.ID}
	type bit struct {
		flags *tl.Param
		n     uint
	}
	// Params sharing a flags bit are present together or not at all.
	present := map[bit]bool{}
	for _, p := range c.Params {
		if !p.Optional() {
			continue
		}
		b := bit{p.Flags, p.Bit}
		on, seen := present[b]
		fits := depth+1+g.typeHeight(p.Type) <= g.opt.MaxDepth
		switch {
		case !seen:
			present[b] = fits && g.r.IntN(2) == 0
		case on && !fits:
			present[b] = false
		}
	}
	for _, p := range c.Params {
		switch {
		case p.Type.Kind() == tl.KindFlags:
		case p.Optional() && !present[bit{p.Flags, p.Bit}]:
		case p.Type.Kind() == tl.KindTrue:
			o.Fields = append(o.Fields, tl.Field{Name: p.Name, Value: true})
		default:
			o.Fields = append(o.Fields, tl.Field{Name: p.Name, Value: g.value(p.Type, depth+1)})
		}
	}
	return o
}

func (g *Generator) value(t *tl.Type, depth int) tl.Value {
	switch t.Kind() {
	case tl.KindInt:
		return g.int32()
	case tl.KindLong:
		return g.int64()
	case tl.KindDouble:
		return g.double()
	case tl.KindString:
		return string(g.bytes())
	case tl.KindBytes:
		return g.bytes()
	case tl.KindInt128:
		var v tl.Int128
		g.fill(v[:])
		return v
	case tl.KindInt256:
		var v tl.Int256
		g.fill(v[:])
		return v
	case tl.KindBool:
		return g.r.IntN(2) == 0
	case tl.KindVector, tl.KindBareVector:
		n := 0
		if depth+1+g.typeHeight(t.Elem()) <= g.opt.MaxDepth {
			n = g.r.IntN(g.opt.MaxVector + 1)
		}
		vals := make([]tl.Value, n)
		for i := range vals {
			vals[i] = g.value(t.Elem(), depth+1)
		}
		return vals
	case tl.KindObject:
		return g.object(g.pick(t.Constructors(), depth), depth)
	case tl.KindBareObject:
		return g.object(t.Constructor(), depth)
	case tl.KindAny, tl.KindTypeVar:
		return g.object(g.pick(g.ctors, depth), depth)
	case tl.KindCall:
		return g.object(g.pick(g.funcs, depth), depth)
	}
	panic(fmt.Sprintf("tltest: no value for %s", t))
}

func (g *Generator) int32() int32 {
	switch g.r.IntN(8) {
	case 0:
		return 0
	case 1:
		return -1
	case 2:
		return math.MinInt32
	case 3:
		return math.MaxInt32
	case 4:
		return g.r.Int32N(256)
	}
	return int32(g.r.Uint32()) //nolint:gosec // G115: random bits
}

func (g *Generator) int64() int64 {
	switch g.r.IntN(8) {
	case 0:
		return 0
	case 1:
		return -1
	case 2:
		return math.MinInt64
	case 3:
		return math.MaxInt64
	case 4:
		return int64(g.r.IntN(1 << 20))
	}
	return int64(g.r.Uint64()) //nolint:gosec // G115: random bits
}

func (g *Generator) double() float64 {
	switch g.r.IntN(10) {
	case 0:
		return 0
	case 1:
		return math.Copysign(0, -1)
	case 2:
		return math.Inf(1)
	case 3:
		return math.Inf(-1)
	case 4:
		return math.Float64frombits(0x7ff8000000000000 | g.r.Uint64()&0xfffffffffffff) // a NaN with a payload
	case 5:
		return math.SmallestNonzeroFloat64
	case 6:
		return g.r.Float64() * 1000
	}
	return math.Float64frombits(g.r.Uint64())
}

// lengths around the 1-byte/4-byte length forms and the padding.
var lengths = []int{0, 1, 2, 3, 4, 5, 7, 8, 252, 253, 254, 255, 256, 257, 1024}

func (g *Generator) bytes() []byte {
	n := g.r.IntN(24)
	if g.r.IntN(4) == 0 {
		n = lengths[g.r.IntN(len(lengths))]
	}
	b := make([]byte, n)
	g.fill(b)
	return b
}

func (g *Generator) fill(b []byte) {
	for i := range b {
		b[i] = byte(g.r.Uint32() & 0xff)
	}
}

// Equal reports whether two values are equal as the decoder produces them: doubles compare by their bits (so NaNs
// with the same payload are equal), and a nil []byte, []tl.Value or field list equals an empty one.
func Equal(a, b tl.Value) bool { return Diff(a, b) == "" }

// Diff returns where two values first differ ("" if they are equal), for test messages. It never prints values.
func Diff(a, b tl.Value) string { return diff(a, b, "") }

func diff(a, b tl.Value, path string) string {
	at := func(what string) string {
		if path == "" {
			return what
		}
		return path + ": " + what
	}
	switch x := a.(type) {
	case float64:
		y, ok := b.(float64)
		if !ok || math.Float64bits(x) != math.Float64bits(y) {
			return at("double differs")
		}
		return ""
	case []byte:
		y, ok := b.([]byte)
		if !ok || string(x) != string(y) {
			return at("bytes differ")
		}
		return ""
	case []tl.Value:
		y, ok := b.([]tl.Value)
		if !ok || len(x) != len(y) {
			return at("vector length or type differs")
		}
		for i := range x {
			if d := diff(x[i], y[i], fmt.Sprintf("%s[%d]", path, i)); d != "" {
				return d
			}
		}
		return ""
	case *tl.Object:
		y, ok := b.(*tl.Object)
		if !ok || (x == nil) != (y == nil) {
			return at("object differs from a non-object")
		}
		if x == nil {
			return ""
		}
		if x.Name != y.Name || x.ID != y.ID {
			return at(fmt.Sprintf("constructor %s#%08x != %s#%08x", x.Name, x.ID, y.Name, y.ID))
		}
		if len(x.Fields) != len(y.Fields) {
			return at(fmt.Sprintf("%s: %d fields != %d", x.Name, len(x.Fields), len(y.Fields)))
		}
		for i := range x.Fields {
			if x.Fields[i].Name != y.Fields[i].Name {
				return at(fmt.Sprintf("%s: field %s != %s", x.Name, x.Fields[i].Name, y.Fields[i].Name))
			}
			if d := diff(x.Fields[i].Value, y.Fields[i].Value, path+"."+x.Fields[i].Name); d != "" {
				return d
			}
		}
		return ""
	case int32, int64, string, bool, tl.Int128, tl.Int256:
		if a != b {
			return at(fmt.Sprintf("%T differs", a))
		}
		return ""
	}
	return at(fmt.Sprintf("unexpected type %T", a))
}
