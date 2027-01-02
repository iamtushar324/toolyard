package codemode

import (
	"bytes"
	"encoding/json"
	"strings"
)

// compactWidth is how long a value may be to stay on one line.
const compactWidth = 120

// compactJSON lays JSON out for reading at little cost: a value that fits
// in compactWidth characters stays on one line, and only longer ones open
// up, two spaces a level. Indenting every field (what json.Indent does)
// spends about a third of a typical answer on spaces. The HTML escapes Go's
// encoder puts in strings (\u003c) come out as the characters they stand
// for. Anything that is not JSON is returned as it is.
func compactJSON(raw []byte) string {
	var buf bytes.Buffer
	if json.Compact(&buf, raw) != nil {
		return string(raw)
	}
	src := buf.Bytes()
	// end[i] is the index of the bracket that closes the one at i. Brackets
	// nest at most 10,000 deep: json.Compact refuses more.
	end := make([]int32, len(src))
	var open []int32
	for i := 0; i < len(src); i++ {
		switch src[i] {
		case '"':
			i = stringEnd(src, i)
		case '{', '[':
			open = append(open, int32(i))
		case '}', ']':
			start := open[len(open)-1]
			open = open[:len(open)-1]
			end[start] = int32(i)
		}
	}
	var b strings.Builder
	b.Grow(len(src) + len(src)/8)
	depth := 0
	newline := func() {
		b.WriteByte('\n')
		for range depth {
			b.WriteString("  ")
		}
	}
	// inline is the index up to which everything stays on one line.
	inline := -1
	for i := 0; i < len(src); i++ {
		switch c := src[i]; c {
		case '"':
			e := stringEnd(src, i)
			writeUnescaped(&b, src[i:e+1])
			i = e
		case '{', '[':
			b.WriteByte(c)
			if i > inline && int(end[i])-i+2*depth <= compactWidth {
				inline = int(end[i])
			}
			if i > inline {
				depth++
				newline()
			}
		case '}', ']':
			if i > inline {
				depth--
				newline()
			}
			b.WriteByte(c)
		case ',':
			b.WriteByte(c)
			if i > inline {
				newline()
			} else {
				b.WriteByte(' ')
			}
		case ':':
			b.WriteString(": ")
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// stringEnd is the index of the quote that closes the string at i.
func stringEnd(src []byte, i int) int {
	for i++; i < len(src); i++ {
		switch src[i] {
		case '\\':
			i++
		case '"':
			return i
		}
	}
	return len(src) - 1
}

// writeUnescaped writes a JSON string with the HTML escapes undone.
func writeUnescaped(b *strings.Builder, s []byte) {
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		if s[i+1] == 'u' && i+6 <= len(s) {
			switch strings.ToLower(string(s[i+2 : i+6])) {
			case "003c":
				b.WriteByte('<')
				i += 5
				continue
			case "003e":
				b.WriteByte('>')
				i += 5
				continue
			case "0026":
				b.WriteByte('&')
				i += 5
				continue
			}
		}
		b.WriteByte(s[i])
		b.WriteByte(s[i+1])
		i++
	}
}
