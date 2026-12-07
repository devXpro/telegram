package core

import (
	"fmt"
	"strings"
	"unicode"
)

// Characters a person cannot see in a draft. The draft shows the text exactly as it goes out, so what is invisible
// there would go out unseen: Unicode tag characters are refused outright (they have no use in a chat but to hide
// text), and every other invisible or direction-changing character is shown escaped, with a warning line. The send
// takes the text back as the draft shows it (escaped), so the client's approval dialog shows the escapes too.

// tagChar reports a Unicode tag character, U+E0000..U+E007F: invisible in every common client.
func tagChar(r rune) bool { return r >= 0xE0000 && r <= 0xE007F }

// hasTags reports whether s holds a Unicode tag character.
func hasTags(s string) bool { return strings.IndexFunc(s, tagChar) >= 0 }

func tagsRefused(what string) error {
	return &Error{Code: "invisible_text", Words: what + " holds Unicode tag characters (U+E0000 to U+E007F). They " +
		"are invisible in chats, so the person could not see what goes out; remove them. (This also refuses the " +
		"tag-sequence flags of England, Scotland and Wales.)"}
}

// invisible reports a character the person does not see: a format character (zero-width space, joiner and
// non-joiner, the word joiner, LRM and RLM, the bidi embeddings, overrides and isolates, the BOM, the soft hyphen…),
// a Hangul filler, the combining grapheme joiner, or a control character other than tab and line breaks.
func invisible(r rune) bool {
	switch r {
	case '\t', '\n', '\r':
		return false
	case 0x034F, 0x115F, 0x1160, 0x3164, 0xFFA0:
		return true
	}
	return unicode.In(r, unicode.Cf, unicode.Cc)
}

// hiddenAt reports whether rs[i] is a character the person does not see in a draft. A zero-width joiner between two
// emoji (an emoji ZWJ sequence such as a family, or a profession) is part of a visible picture, not hidden.
func hiddenAt(rs []rune, i int) bool {
	if !invisible(rs[i]) {
		return false
	}
	if rs[i] != 0x200D {
		return true
	}
	j := i - 1
	for j >= 0 && (rs[j] == 0xFE0F || rs[j] == 0xFE0E || rs[j] >= 0x1F3FB && rs[j] <= 0x1F3FF) {
		j-- // a variation selector or a skin tone belongs to the emoji before the joiner
	}
	return j < 0 || i+1 >= len(rs) || !unicode.Is(unicode.So, rs[j]) || !unicode.Is(unicode.So, rs[i+1])
}

// hidden counts the characters of s the person does not see, with their code points, each once, in order.
func hidden(s string) (n int, points []string) {
	rs := []rune(s)
	seen := map[rune]bool{}
	for i, r := range rs {
		if !hiddenAt(rs, i) {
			continue
		}
		n++
		if !seen[r] {
			seen[r] = true
			points = append(points, codePoint(r))
		}
	}
	return n, points
}

// escapeOpen opens an escape in a draft; a literal one is escaped too, so every ⟦ a draft shows starts an escape.
const escapeOpen = '⟦'

// reveal shows every character of s the person does not see as its code point in brackets, ⟦U+200B⟧, and a literal
// ⟦ as ⟦U+27E6⟧: no two texts are shown alike, so the shown text stands for exactly one text that goes out (the
// send's arguments carry it).
func reveal(s string) string {
	rs := []rune(s)
	var b strings.Builder
	for i, r := range rs {
		if r == escapeOpen || hiddenAt(rs, i) {
			b.WriteString("⟦" + codePoint(r) + "⟧")
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func codePoint(r rune) string { return fmt.Sprintf("U+%04X", r) }

// hiddenWarning is the draft's warning line about the hidden characters of a text, "" when it has none.
func hiddenWarning(what, s string) string {
	n, points := hidden(s)
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("Warning: %s holds %d invisible or direction-changing character(s) (%s). They are shown as "+
		"⟦U+…⟧ below and go out as they are: ask the person whether they are meant.\n", what, n,
		strings.Join(points, ", "))
}
