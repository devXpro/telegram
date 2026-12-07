package tl

import (
	"errors"
	"fmt"
	"hash/crc32"
	"strconv"
	"strings"
)

// resolver turns parsed type expressions into types. At build time it shares the vector, call and type variable
// types it makes; at run time (Schema.Type) it makes fresh ones, so a built schema is never modified.
type resolver struct {
	s     *Schema
	cache bool
	calls map[string]*Type
	tvars map[string]*Type
}

func isBoxedName(name string) bool {
	last := name[strings.LastIndexByte(name, '.')+1:]
	return last != "" && last[0] >= 'A' && last[0] <= 'Z'
}

func newSchema() *Schema {
	return &Schema{
		ctorByID:    map[uint32]*Combinator{},
		ctorByName:  map[string]*Combinator{},
		fnByID:      map[uint32]*Combinator{},
		fnByName:    map[string]*Combinator{},
		types:       map[string]*Type{},
		bare:        map[*Combinator]*Type{},
		vectors:     map[*Type]*Type{},
		bareVectors: map[*Type]*Type{},
	}
}

func build(decls []*rawDecl) (*Schema, error) {
	s := newSchema()
	r := &resolver{s: s, cache: true, calls: map[string]*Type{}, tvars: map[string]*Type{}}
	combs := make([]*Combinator, len(decls))

	// Pass 1: names, and the boxed types the constructors belong to.
	for i, d := range decls {
		c := &Combinator{Name: d.name, ID: d.id, Function: d.function, line: d.line, typeVars: d.typeVars}
		combs[i] = c
		if err := s.declare(c, d); err != nil {
			return nil, err
		}
	}

	// Pass 2: params and function results.
	for i, d := range decls {
		c := combs[i]
		if err := r.resolveParams(c, d); err != nil {
			return nil, err
		}
		if !d.function {
			continue
		}
		t, err := r.resolve(d.result, d.typeVars)
		if err != nil {
			return nil, fmt.Errorf("tl: line %d: %s: result: %w", d.line, d.name, err)
		}
		switch t.kind {
		case KindFlags, KindTrue, KindCall:
			return nil, fmt.Errorf("tl: line %d: %s: %s cannot be a result", d.line, d.name, t)
		}
		c.Result = t
	}

	// Pass 3: sizes of bare constructors (and bare cycles), vector elements, implicit ids, the id maps.
	for _, c := range s.constructors {
		if _, err := s.bareMin(c, 0); err != nil {
			return nil, err
		}
	}
	for _, c := range combs {
		for _, p := range c.Params {
			if err := checkElems(p.Type); err != nil {
				return nil, fmt.Errorf("tl: line %d: %s.%s: %w", c.line, c.Name, p.Name, err)
			}
		}
		if err := checkElems(c.Result); err != nil {
			return nil, fmt.Errorf("tl: line %d: %s: result: %w", c.line, c.Name, err)
		}
	}
	for i, d := range decls {
		c := combs[i]
		if !d.hasID {
			c.ID = crc32.ChecksumIEEE([]byte(canonical(c)))
		}
		if c.Function {
			s.fnByID[c.ID] = c // a later declaration wins, see FunctionByID
			continue
		}
		if prev := s.ctorByID[c.ID]; prev != nil {
			return nil, fmt.Errorf("tl: line %d: constructor %s has the id #%08x of %s", d.line, c.Name, c.ID, prev.Name)
		}
		s.ctorByID[c.ID] = c
	}
	if t := s.types["Bool"]; t != nil {
		for _, c := range t.ctors {
			if (c.ID != boolTrueID && c.ID != boolFalseID) || len(c.Params) != 0 {
				return nil, fmt.Errorf("tl: line %d: Bool constructors must be boolFalse#bc799737 and boolTrue#997275b5",
					c.line)
			}
		}
	}
	return s, nil
}

// declare registers a combinator's name and, for a constructor, its boxed type and bare type.
func (s *Schema) declare(c *Combinator, d *rawDecl) error {
	if d.function {
		if prev := s.fnByName[c.Name]; prev != nil {
			return fmt.Errorf("tl: line %d: function %s is already declared on line %d", d.line, c.Name, prev.line)
		}
		s.fnByName[c.Name] = c
		s.functions = append(s.functions, c)
		return nil
	}
	if len(d.typeVars) > 0 {
		return fmt.Errorf("tl: line %d: %s: only functions can be generic", d.line, c.Name)
	}
	if prev := s.ctorByName[c.Name]; prev != nil {
		return fmt.Errorf("tl: line %d: constructor %s is already declared on line %d", d.line, c.Name, prev.line)
	}
	if builtinNames[c.Name] || c.Name == "true" && len(d.params) > 0 {
		return fmt.Errorf("tl: line %d: %s cannot be redefined", d.line, c.Name)
	}
	s.ctorByName[c.Name] = c
	s.constructors = append(s.constructors, c)
	s.bare[c] = &Type{kind: KindBareObject, name: c.Name, ctor: c, min: -1}
	res := d.result
	if res.hash || res.bang || res.percent || len(res.args) > 0 || !isBoxedName(res.name) || res.name == "Vector" {
		return fmt.Errorf("tl: line %d: %s: a constructor's result must be a boxed type name, not %s", d.line, c.Name,
			res)
	}
	if res.name == "Object" {
		c.Result = typeAny
		return nil
	}
	t := s.types[res.name]
	if t == nil {
		t = &Type{kind: KindObject, name: res.name, min: 4}
		if res.name == "Bool" {
			t.kind = KindBool
		}
		s.types[res.name] = t
		s.typeOrder = append(s.typeOrder, t)
	}
	t.ctors = append(t.ctors, c)
	c.Result = t
	return nil
}

func (r *resolver) resolveParams(c *Combinator, d *rawDecl) error {
	seen := map[string]bool{}
	for _, rp := range d.params {
		if seen[rp.name] {
			return fmt.Errorf("tl: line %d: %s: param %s is declared twice", rp.line, c.Name, rp.name)
		}
		seen[rp.name] = true
		t, err := r.resolve(rp.typ, d.typeVars)
		if err != nil {
			return fmt.Errorf("tl: line %d: %s.%s: %w", rp.line, c.Name, rp.name, err)
		}
		prm := &Param{Name: rp.name, Type: t, index: len(c.Params), typeText: rp.typ.String()}
		if rp.cond != nil {
			prm.typeText = rp.cond.field + "." + strconv.Itoa(rp.cond.bit) + "?" + prm.typeText
			for _, q := range c.Params {
				if q.Name == rp.cond.field && q.Type.kind == KindFlags {
					prm.Flags = q
				}
			}
			if prm.Flags == nil {
				return fmt.Errorf("tl: line %d: %s.%s: %s is not an earlier # param", rp.line, c.Name, rp.name,
					rp.cond.field)
			}
			prm.Bit = uint(rp.cond.bit)
		}
		switch t.kind {
		case KindFlags:
			if prm.Flags != nil {
				return fmt.Errorf("tl: line %d: %s.%s: a # param cannot be conditional", rp.line, c.Name, rp.name)
			}
			prm.slot = c.flagWords
			c.flagWords++
		case KindTrue:
			if prm.Flags == nil {
				return fmt.Errorf("tl: line %d: %s.%s: true is only valid as flags.N?true", rp.line, c.Name, rp.name)
			}
		case KindTypeVar:
			return fmt.Errorf("tl: line %d: %s.%s: a type variable is passed as !%s", rp.line, c.Name, rp.name, t.name)
		case KindCall:
			if !c.Function {
				return fmt.Errorf("tl: line %d: %s.%s: !%s is only valid in functions", rp.line, c.Name, rp.name, t.name)
			}
		}
		c.Params = append(c.Params, prm)
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// resolve resolves a type expression at run time, without modifying the schema.
func (s *Schema) resolve(rt *rawType, vars []string) (*Type, error) {
	return (&resolver{s: s}).resolve(rt, vars)
}

func (r *resolver) resolve(rt *rawType, vars []string) (*Type, error) {
	s := r.s
	switch {
	case rt.hash:
		return typeFlags, nil
	case rt.bang:
		if !contains(vars, rt.name) {
			return nil, fmt.Errorf("!%s: %s is not a type variable of the declaration", rt.name, rt.name)
		}
		return r.shared(r.calls, KindCall, rt.name), nil
	case rt.percent:
		t := s.types[rt.name]
		if t == nil || t.kind != KindObject || len(t.ctors) != 1 {
			return nil, fmt.Errorf("%%%s: not a type with exactly one constructor", rt.name)
		}
		return s.bare[t.ctors[0]], nil
	}
	if len(rt.args) > 0 {
		if rt.name != "Vector" && rt.name != "vector" {
			return nil, fmt.Errorf("%s: only Vector and vector take type arguments", rt)
		}
		if len(rt.args) != 1 {
			return nil, fmt.Errorf("%s: a vector takes one type argument", rt)
		}
		elem, err := r.resolve(rt.args[0], vars)
		if err != nil {
			return nil, err
		}
		switch elem.kind {
		case KindFlags, KindTrue, KindCall, KindTypeVar:
			return nil, fmt.Errorf("%s: %s cannot be a vector element", rt, elem)
		}
		return r.vectorOf(elem, rt.name == "Vector"), nil
	}
	switch {
	case rt.name == "Vector" || rt.name == "vector":
		return nil, fmt.Errorf("%s needs an element type", rt.name)
	case contains(vars, rt.name):
		return r.shared(r.tvars, KindTypeVar, rt.name), nil
	case rt.name == "true":
		return typeTrue, nil
	case rt.name == "Object":
		return typeAny, nil
	}
	if t := primitives[rt.name]; t != nil {
		return t, nil
	}
	if t := s.types[rt.name]; t != nil {
		return t, nil
	}
	if !isBoxedName(rt.name) {
		if c := s.ctorByName[rt.name]; c != nil {
			return s.bare[c], nil
		}
	}
	return nil, fmt.Errorf("unknown type %s", rt.name)
}

func (r *resolver) shared(m map[string]*Type, kind Kind, name string) *Type {
	if t := m[name]; t != nil {
		return t
	}
	t := &Type{kind: kind, name: name, min: 4}
	if r.cache {
		m[name] = t
	}
	return t
}

func (r *resolver) vectorOf(elem *Type, boxed bool) *Type {
	m, kind, size := r.s.bareVectors, KindBareVector, 4
	if boxed {
		m, kind, size = r.s.vectors, KindVector, 8
	}
	if t := m[elem]; t != nil {
		return t
	}
	t := &Type{kind: kind, elem: elem, min: size}
	if r.cache {
		m[elem] = t
	}
	return t
}

var errBareCycle = errors.New("bare type cycle")

// checkElems rejects vectors whose elements can take no bytes on the wire (bare constructors without unconditional
// params): their count could not be checked against the input, so a few bytes could ask for a million values.
func checkElems(t *Type) error {
	for ; t.kind == KindVector || t.kind == KindBareVector; t = t.elem {
		if t.elem.min == 0 {
			return fmt.Errorf("%s: elements that take no bytes are not supported", t)
		}
	}
	return nil
}

// bareMin computes the minimal size of a constructor's bare form: the sum of its unconditional params' sizes.
func (s *Schema) bareMin(c *Combinator, depth int) (int, error) {
	t := s.bare[c]
	switch {
	case t.min >= 0:
		return t.min, nil
	case t.min == -2:
		return 0, fmt.Errorf("tl: line %d: %s: %w", c.line, c.Name, errBareCycle)
	case depth > maxBareNesting:
		return 0, fmt.Errorf("tl: line %d: %s: bare types nested deeper than %d", c.line, c.Name, maxBareNesting)
	}
	t.min = -2 // in progress
	size := 0
	for _, p := range c.Params {
		if p.Flags != nil {
			continue
		}
		m := p.Type.min
		if p.Type.kind == KindBareObject {
			var err error
			if m, err = s.bareMin(p.Type.ctor, depth+1); err != nil {
				return 0, err
			}
		}
		size += m
	}
	t.min = size
	return size, nil
}

// canonical returns the normalized declaration whose CRC32 is the TL id: no id, no ?true params, {X:Type} as
// X:Type, a bytes param as string, and Vector<T> as "Vector T".
func canonical(c *Combinator) string {
	var sb strings.Builder
	sb.WriteString(c.Name)
	for _, v := range c.typeVars {
		sb.WriteString(" " + v + ":Type")
	}
	for _, p := range c.Params {
		if p.Type.kind == KindTrue {
			continue
		}
		text := p.typeText
		if text == "bytes" {
			text = "string"
		} else if p.Flags != nil && strings.HasSuffix(text, "?bytes") {
			text = strings.TrimSuffix(text, "bytes") + "string"
		}
		sb.WriteString(" " + p.Name + ":" + text)
	}
	sb.WriteString(" = " + c.Result.String())
	return strings.NewReplacer("<", " ", ">", "").Replace(sb.String())
}
