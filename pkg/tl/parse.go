package tl

import (
	"fmt"
	"strconv"
	"strings"
)

// maxTypeNesting bounds nested type arguments (Vector<Vector<…>>) in a schema, so a hostile schema text cannot
// exhaust the stack.
const maxTypeNesting = 32

// maxBareNesting bounds chains of bare constructors inside bare constructors.
const maxBareNesting = 256

// Parse reads a TL schema.
//
// It understands the ---types--- and ---functions--- sections, // and /* */ comments, explicit ids (name#1a2b3c4d)
// and implicit ones (the CRC32 of the normalized declaration, as TL defines it), flags words (flags:#, flags2:#),
// conditional params (name:flags.N?Type, including ?true), Bool, Vector<T> and vector<T>, boxed type names, bare
// constructor names, %Type, and generic functions ({X:Type} with !X and the result X).
//
// The builtin declarations (int ? = Int; vector {t:Type} # [ t ] = Vector t; int128 4*[ int ] = Int128; …) are
// skipped: int, long, double, string, bytes, int128, int256 and vector are always built in. The boxed forms of the
// primitives (Int, Long, …) are not supported as types.
func Parse(src []byte) (*Schema, error) {
	decls, err := parseDecls(src)
	if err != nil {
		return nil, err
	}
	return build(decls)
}

// ---- lexer ----

type tokKind uint8

const (
	tokEOF     tokKind = iota
	tokIdent           // a name, possibly dotted: messages.Messages
	tokNumber          // decimal digits
	tokID              // the hex digits of name#1a2b3c4d
	tokHash            // # as a type
	tokPunct           // one of : ? = ; { } < > [ ] ! % * , ( ) .
	tokSection         // ---types--- or ---functions---: text is "types" or "functions"
)

type token struct {
	kind tokKind
	text string
	line int
}

func (t token) String() string {
	switch t.kind {
	case tokEOF:
		return "end of input"
	case tokID:
		return fmt.Sprintf("id #%s", t.text)
	case tokSection:
		return fmt.Sprintf("section ---%s---", t.text)
	}
	return fmt.Sprintf("%q", t.text)
}

type lexer struct {
	src     []byte
	pos     int
	line    int
	identAt int // the position right after the last identifier, -1 if none
}

func newLexer(src []byte) *lexer { return &lexer{src: src, line: 1, identAt: -1} }

func isLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' }
func isDigit(c byte) bool  { return c >= '0' && c <= '9' }
func isHex(c byte) bool    { return isDigit(c) || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' }

func (l *lexer) errorf(format string, args ...any) error {
	return fmt.Errorf("tl: line %d: %s", l.line, fmt.Sprintf(format, args...))
}

// skip skips whitespace and comments.
func (l *lexer) skip() error {
	for l.pos < len(l.src) {
		c := l.src[l.pos]
		switch {
		case c == '\n':
			l.line++
			l.pos++
		case c == ' ' || c == '\t' || c == '\r' || c == '\f' || c == '\v':
			l.pos++
		case c == '/' && l.pos+1 < len(l.src) && l.src[l.pos+1] == '/':
			for l.pos < len(l.src) && l.src[l.pos] != '\n' {
				l.pos++
			}
		case c == '/' && l.pos+1 < len(l.src) && l.src[l.pos+1] == '*':
			start := l.line
			l.pos += 2
			for {
				if l.pos+1 >= len(l.src) {
					return fmt.Errorf("tl: line %d: unterminated comment", start)
				}
				if l.src[l.pos] == '*' && l.src[l.pos+1] == '/' {
					l.pos += 2
					break
				}
				if l.src[l.pos] == '\n' {
					l.line++
				}
				l.pos++
			}
		default:
			return nil
		}
	}
	return nil
}

func (l *lexer) next() (token, error) {
	if err := l.skip(); err != nil {
		return token{}, err
	}
	if l.pos >= len(l.src) {
		return token{kind: tokEOF, line: l.line}, nil
	}
	start, c := l.pos, l.src[l.pos]
	afterIdent := l.identAt == start
	l.identAt = -1
	switch {
	case isLetter(c):
		l.pos++
		for l.pos < len(l.src) {
			c := l.src[l.pos]
			if isLetter(c) || isDigit(c) {
				l.pos++
				continue
			}
			// A dot continues a namespaced name only when a letter follows: flags.0 is flags, '.', 0.
			if c == '.' && l.pos+1 < len(l.src) && isLetter(l.src[l.pos+1]) {
				l.pos++
				continue
			}
			break
		}
		l.identAt = l.pos
		return token{kind: tokIdent, text: string(l.src[start:l.pos]), line: l.line}, nil
	case isDigit(c):
		for l.pos < len(l.src) && isDigit(l.src[l.pos]) {
			l.pos++
		}
		return token{kind: tokNumber, text: string(l.src[start:l.pos]), line: l.line}, nil
	case c == '#':
		l.pos++
		if afterIdent && l.pos < len(l.src) && isHex(l.src[l.pos]) {
			for l.pos < len(l.src) && isHex(l.src[l.pos]) {
				l.pos++
			}
			return token{kind: tokID, text: string(l.src[start+1 : l.pos]), line: l.line}, nil
		}
		return token{kind: tokHash, text: "#", line: l.line}, nil
	case c == '-':
		rest := l.src[l.pos:]
		for _, sec := range []string{"types", "functions"} {
			marker := "---" + sec + "---"
			if len(rest) >= len(marker) && string(rest[:len(marker)]) == marker {
				l.pos += len(marker)
				return token{kind: tokSection, text: sec, line: l.line}, nil
			}
		}
		return token{}, l.errorf("unexpected %q", c)
	case strings.IndexByte(":?=;{}<>[]!%*,().", c) >= 0:
		l.pos++
		return token{kind: tokPunct, text: string(c), line: l.line}, nil
	}
	return token{}, l.errorf("unexpected character %q", c)
}

// ---- parser ----

type rawType struct {
	bang    bool // !X
	percent bool // %Type
	hash    bool // #
	name    string
	args    []*rawType
}

// String returns the type as written, without spaces.
func (rt *rawType) String() string {
	switch {
	case rt.hash:
		return "#"
	case rt.bang:
		return "!" + rt.name
	case rt.percent:
		return "%" + rt.name
	}
	if len(rt.args) == 0 {
		return rt.name
	}
	args := make([]string, len(rt.args))
	for i, a := range rt.args {
		args[i] = a.String()
	}
	return rt.name + "<" + strings.Join(args, ",") + ">"
}

type rawCond struct {
	field string
	bit   int
}

type rawParam struct {
	name string
	cond *rawCond
	typ  *rawType
	line int
}

type rawDecl struct {
	name     string
	id       uint32
	hasID    bool
	function bool
	line     int
	typeVars []string
	params   []rawParam
	result   *rawType
}

type parser struct {
	lx  *lexer
	tok token
}

func (p *parser) next() error {
	t, err := p.lx.next()
	if err != nil {
		return err
	}
	p.tok = t
	return nil
}

func (p *parser) errorf(format string, args ...any) error {
	return fmt.Errorf("tl: line %d: %s", p.tok.line, fmt.Sprintf(format, args...))
}

func (p *parser) isPunct(s string) bool { return p.tok.kind == tokPunct && p.tok.text == s }

func (p *parser) expectPunct(s string) error {
	if !p.isPunct(s) {
		return p.errorf("expected %q, found %s", s, p.tok)
	}
	return p.next()
}

func (p *parser) expectIdent() (string, error) {
	if p.tok.kind != tokIdent {
		return "", p.errorf("expected a name, found %s", p.tok)
	}
	name := p.tok.text
	return name, p.next()
}

// builtinNames are always built in; their declarations are skipped.
var builtinNames = map[string]bool{
	"int": true, "long": true, "double": true, "string": true, "bytes": true, "int128": true, "int256": true,
	"vector": true,
}

func parseDecls(src []byte) ([]*rawDecl, error) {
	p := &parser{lx: newLexer(src)}
	if err := p.next(); err != nil {
		return nil, err
	}
	var decls []*rawDecl
	function := false
	for p.tok.kind != tokEOF {
		if p.tok.kind == tokSection {
			function = p.tok.text == "functions"
			if err := p.next(); err != nil {
				return nil, err
			}
			continue
		}
		d, err := p.parseDecl(function)
		if err != nil {
			return nil, err
		}
		if d != nil {
			decls = append(decls, d)
		}
	}
	return decls, nil
}

// skipDecl skips to the end of a builtin declaration.
func (p *parser) skipDecl(line int) error {
	for !p.isPunct(";") {
		if p.tok.kind == tokEOF || p.tok.kind == tokSection {
			return fmt.Errorf("tl: line %d: unterminated declaration", line)
		}
		if err := p.next(); err != nil {
			return err
		}
	}
	return p.next()
}

// parseDecl parses one declaration; it returns nil for a skipped builtin.
func (p *parser) parseDecl(function bool) (*rawDecl, error) {
	if p.tok.kind != tokIdent {
		return nil, p.errorf("expected a declaration, found %s", p.tok)
	}
	d := &rawDecl{name: p.tok.text, function: function, line: p.tok.line}
	if err := p.next(); err != nil {
		return nil, err
	}
	if p.tok.kind == tokID {
		if len(p.tok.text) > 8 {
			return nil, p.errorf("id #%s is longer than 32 bits", p.tok.text)
		}
		id, err := strconv.ParseUint(p.tok.text, 16, 32)
		if err != nil {
			return nil, p.errorf("bad id #%s", p.tok.text)
		}
		d.id, d.hasID = uint32(id), true
		if err := p.next(); err != nil {
			return nil, err
		}
	}
	if builtinNames[d.name] {
		if d.name == "vector" && d.hasID && d.id != vectorID {
			return nil, fmt.Errorf("tl: line %d: vector must have id #%08x, not #%08x", d.line, vectorID, d.id)
		}
		return nil, p.skipDecl(d.line)
	}
	if p.isPunct("?") { // a builtin type declaration such as "int ? = Int;"
		return nil, p.skipDecl(d.line)
	}
	for !p.isPunct("=") {
		switch {
		case p.isPunct("{"):
			if err := p.parseTypeVar(d); err != nil {
				return nil, err
			}
		case p.tok.kind == tokIdent:
			prm, err := p.parseParam()
			if err != nil {
				return nil, err
			}
			d.params = append(d.params, prm)
		case p.tok.kind == tokEOF:
			return nil, fmt.Errorf("tl: line %d: %s: unterminated declaration", d.line, d.name)
		default:
			return nil, p.errorf("%s: unsupported %s in a declaration", d.name, p.tok)
		}
	}
	if err := p.next(); err != nil { // '='
		return nil, err
	}
	res, err := p.parseType(0)
	if err != nil {
		return nil, err
	}
	d.result = res
	if !p.isPunct(";") {
		return nil, p.errorf("%s: expected \";\" after the result type, found %s", d.name, p.tok)
	}
	return d, p.next()
}

// parseTypeVar parses {X:Type}.
func (p *parser) parseTypeVar(d *rawDecl) error {
	if err := p.next(); err != nil { // '{'
		return err
	}
	name, err := p.expectIdent()
	if err != nil {
		return err
	}
	if err := p.expectPunct(":"); err != nil {
		return err
	}
	kind, err := p.expectIdent()
	if err != nil {
		return err
	}
	if kind != "Type" {
		return p.errorf("{%s:%s}: only {X:Type} is supported", name, kind)
	}
	if err := p.expectPunct("}"); err != nil {
		return err
	}
	d.typeVars = append(d.typeVars, name)
	return nil
}

// parseParam parses name:Type or name:flags.N?Type.
func (p *parser) parseParam() (rawParam, error) {
	prm := rawParam{name: p.tok.text, line: p.tok.line}
	if err := p.next(); err != nil {
		return prm, err
	}
	if err := p.expectPunct(":"); err != nil {
		return prm, err
	}
	if p.tok.kind != tokIdent {
		t, err := p.parseType(0)
		prm.typ = t
		return prm, err
	}
	first := p.tok.text
	if err := p.next(); err != nil {
		return prm, err
	}
	if p.isPunct(".") || p.isPunct("?") {
		if !p.isPunct(".") {
			return prm, p.errorf("%s: a condition needs a bit: %s.N?", prm.name, first)
		}
		if err := p.next(); err != nil {
			return prm, err
		}
		if p.tok.kind != tokNumber {
			return prm, p.errorf("%s: expected a bit number, found %s", prm.name, p.tok)
		}
		bit, err := strconv.Atoi(p.tok.text)
		if err != nil || bit > 31 {
			return prm, p.errorf("%s: bit %s is out of 0..31", prm.name, p.tok.text)
		}
		prm.cond = &rawCond{field: first, bit: bit}
		if err := p.next(); err != nil {
			return prm, err
		}
		if err := p.expectPunct("?"); err != nil {
			return prm, err
		}
		t, err := p.parseType(0)
		prm.typ = t
		return prm, err
	}
	t, err := p.parseTypeArgs(&rawType{name: first}, 0)
	prm.typ = t
	return prm, err
}

// parseType parses !X, %Type, #, or Name with optional <args>.
func (p *parser) parseType(depth int) (*rawType, error) {
	if depth > maxTypeNesting {
		return nil, p.errorf("type nesting deeper than %d", maxTypeNesting)
	}
	switch {
	case p.tok.kind == tokHash:
		return &rawType{hash: true}, p.next()
	case p.isPunct("!"), p.isPunct("%"):
		rt := &rawType{bang: p.tok.text == "!", percent: p.tok.text == "%"}
		if err := p.next(); err != nil {
			return nil, err
		}
		name, err := p.expectIdent()
		rt.name = name
		return rt, err
	case p.tok.kind == tokIdent:
		rt := &rawType{name: p.tok.text}
		if err := p.next(); err != nil {
			return nil, err
		}
		return p.parseTypeArgs(rt, depth)
	}
	return nil, p.errorf("expected a type, found %s", p.tok)
}

func (p *parser) parseTypeArgs(rt *rawType, depth int) (*rawType, error) {
	if !p.isPunct("<") {
		return rt, nil
	}
	for {
		if err := p.next(); err != nil { // '<' or ','
			return nil, err
		}
		arg, err := p.parseType(depth + 1)
		if err != nil {
			return nil, err
		}
		rt.args = append(rt.args, arg)
		if p.isPunct(",") {
			continue
		}
		return rt, p.expectPunct(">")
	}
}
