package inbox

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf16"
)

// A person who decides reads the values of a call. Some characters defeat
// that: a letter of another alphabet that looks like a Latin one, and a
// character that cannot be seen. FlagLookalike says so.

// likeLatin are the alphabets with letters that look like Latin ones. A word
// of one of them alone is ordinary text; a word that mixes one with Latin
// letters is not. Other scripts ("Tシャツ") may stand next to Latin letters.
var likeLatin = []struct {
	name    string
	letters *unicode.RangeTable
}{
	// The wide copies of A-Z and a-z, which Unicode counts as Latin.
	{"full-width", &unicode.RangeTable{R16: []unicode.Range16{{Lo: 0xff21, Hi: 0xff3a, Stride: 1}, {Lo: 0xff41, Hi: 0xff5a, Stride: 1}}}},
	{"Cyrillic", unicode.Cyrillic},
	{"Greek", unicode.Greek},
	{"Armenian", unicode.Armenian},
	{"Cherokee", unicode.Cherokee},
}

// joined are the scripts that spell words with zero-width joiners.
var joined = []*unicode.RangeTable{
	unicode.Arabic, unicode.Devanagari, unicode.Bengali, unicode.Gurmukhi, unicode.Gujarati, unicode.Oriya,
	unicode.Tamil, unicode.Telugu, unicode.Kannada, unicode.Malayalam, unicode.Sinhala,
}

const (
	softHyphen = '\u00ad'
	zeroWidthN = '\u200c' // zero-width non-joiner
	zeroWidthJ = '\u200d' // zero-width joiner
	// Greek letters of units and formulas ("kΩ", "5 μm", "Δt"; \u2126 is the
	// ohm sign). They stand next to Latin letters and look like none.
	greekSymbols = "ΔΩ\u2126μπΣλ"
)

// lookalike finds the first place in text that a person would misread, and
// says what is wrong there: "" when there is nothing.
func lookalike(text []rune) (wrong string, at int) {
	latin, other := false, ""
	for i, r := range text {
		switch {
		case unseen(text, i):
			return "holds a character that cannot be seen or that changes the reading direction", i
		case r == softHyphen: // not seen inside a word, so it ends none
		case !unicode.In(r, unicode.L, unicode.M, unicode.N):
			latin, other = false, ""
		case strings.ContainsRune(greekSymbols, r):
		default:
			alphabet := ""
			for _, a := range likeLatin {
				if unicode.Is(a.letters, r) {
					alphabet = a.name
					break
				}
			}
			switch {
			case alphabet != "":
				if other == "" {
					other, at = alphabet, i
				}
			case unicode.Is(unicode.Latin, r):
				latin = true
			case unicode.IsLetter(r) && !unicode.Is(unicode.Common, r):
				// A letter of another script ends the word ("A社とＢ社"). A
				// mark, a digit and a letter of no script (\u02bc) do not.
				latin, other = false, ""
			}
			if latin && other != "" {
				return "mixes Latin and " + other + " letters in one word", at
			}
		}
	}
	return "", 0
}

// unseen reports whether text[i] cannot be seen or changes the reading
// direction, outside its ordinary uses: a soft hyphen, a joiner inside an
// emoji or in a script that spells with it, the flag of a region, and a
// selector that picks a variant of the character before it.
func unseen(text []rune, i int) bool {
	r := text[i]
	if unicode.Is(unicode.Variation_Selector, r) {
		return i == 0 || !hasVariant(text, i)
	}
	if !unicode.In(r, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point) ||
		r == softHyphen || unicode.Is(unicode.Prepended_Concatenation_Mark, r) { // the second are signs that one sees
		return false
	}
	switch {
	case i == 0:
	case r == zeroWidthJ && i+1 < len(text) && partOfEmoji(text[i-1]) && partOfEmoji(text[i+1]):
		return false
	case r == zeroWidthJ || r == zeroWidthN:
		return !unicode.In(text[i-1], joined...)
	case r > 0xe0060 && r <= 0xe007f:
		// The flags of England, Scotland and Wales: a black flag, then the
		// region in at most six characters like this one.
		flag := i
		for flag > 0 && i-flag < 6 && text[flag] > 0xe0060 {
			flag--
		}
		return text[flag] != '\U0001f3f4'
	}
	return true
}

// hasVariant reports whether the character before the variation selector
// text[i] is one that takes it. Another selector is none, so a row of them
// hides nothing.
func hasVariant(text []rune, i int) bool {
	base, r := text[i-1], text[i]
	switch {
	case r < 0x2000: // the Mongolian ones
		return unicode.IsLetter(base) && unicode.Is(unicode.Mongolian, base)
	case unicode.Is(unicode.Han, base):
		return true
	case strings.ContainsRune("0123456789#*", base): // only in a keycap ("1\ufe0f\u20e3")
		return i+1 < len(text) && text[i+1] == '\u20e3'
	}
	// The named ones are emoji too: ©, ®, ℹ, ‼, ⁉, 〰 and 〽.
	return r <= 0xfe0f && (strings.ContainsRune("\u00a9\u00ae\u2139\u203c\u2049\u3030\u303d", base) || base >= 0x2000 && unicode.IsSymbol(base))
}

func partOfEmoji(r rune) bool { return r == '\ufe0f' || r >= 0x2000 && unicode.IsSymbol(r) }

// lookalikeFlag is FlagLookalike for a call with params, or no flag.
func lookalikeFlag(params map[string]Constraint) []Flag {
	why := lookalikeWhy(params)
	if why == "" {
		return nil
	}
	return []Flag{{Level: LevelRed, Label: FlagLookalike, Why: why, Source: "rule"}}
}

// lookalikeWhy is the reason for FlagLookalike: the first name or value in
// params that a person would misread, "" when there is none.
func lookalikeWhy(params map[string]Constraint) string {
	for _, p := range sortedConstraintKeys(params) {
		if why := misread("The parameter name", p); why != "" {
			return why
		}
		c, name := params[p], plainText([]rune(p), 0)
		for _, v := range []any{c.Eq, c.In, c.Prefix} {
			if why := lookalikeInside(name, v); why != "" {
				return why
			}
		}
	}
	return ""
}

func lookalikeInside(param string, v any) string {
	switch x := v.(type) {
	case string:
		return misread("The "+param+" parameter", x)
	case []any:
		for _, e := range x {
			if why := lookalikeInside(param, e); why != "" {
				return why
			}
		}
	case map[string]any:
		for _, k := range sortedKeys(x) {
			if why := misread("A name inside the "+param+" parameter", k); why != "" {
				return why
			}
			if why := lookalikeInside(param, x[k]); why != "" {
				return why
			}
		}
	}
	return ""
}

func misread(what, s string) string {
	text := []rune(s)
	wrong, at := lookalike(text)
	if wrong == "" {
		return ""
	}
	return what + " " + wrong + ": " + plainText(text, at) + "."
}

// plainText is the part of text around at, in quotes. Every character that is
// not plain English text is written as its code, as on the approval card.
func plainText(text []rune, at int) string {
	const most = 64
	from := max(0, at-most/2)
	to := min(len(text), from+most)
	var b strings.Builder
	if from > 0 {
		b.WriteString("…")
	}
	b.WriteByte('"')
	for _, u := range utf16.Encode(text[from:to]) {
		switch {
		case u == '"' || u == '\\':
			b.WriteByte('\\')
			b.WriteByte(byte(u))
		case u >= 0x20 && u < 0x7f:
			b.WriteByte(byte(u))
		default:
			fmt.Fprintf(&b, `\u%04x`, u)
		}
	}
	b.WriteByte('"')
	if to < len(text) {
		b.WriteString("…")
	}
	return b.String()
}
