package lexq

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// This file makes text that the client did not write, such as LexQ's message or a key of the
// facts, fit for one line of a log.

// unprintable reports whether a character would break the line it is on or change how the line
// reads: a control character (Cc) such as a line feed, a format character (Cf) such as a
// right-to-left override, a surrogate (Cs), or a line or paragraph separator (Zl and Zp). It
// also reports a code point that the Unicode tables of this Go version leave unassigned (Cn),
// because a later version of Unicode can make it a format character.
func unprintable(r rune) bool {
	if r < utf8.RuneSelf {
		return r < ' ' || r == 0x7f
	}
	return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Cs, unicode.Zl, unicode.Zp, unicode.Cn)
}

// decodeRune returns the first character of s and its length in bytes. Unlike
// [utf8.DecodeRuneInString], it reads the three bytes that stand for a surrogate, such as
// "\xed\xa0\x80" for U+D800, as that surrogate. Any other byte that is not part of a UTF-8
// character comes back as utf8.RuneError with length 1.
func decodeRune(s string) (rune, int) {
	r, size := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError && size == 1 && len(s) >= 3 && s[0] == 0xed && s[1] >= 0xa0 && s[1] <= 0xbf && s[2] >= 0x80 && s[2] <= 0xbf {
		return 0xd000 | rune(s[1]&0x3f)<<6 | rune(s[2]&0x3f), 3
	}
	return r, size
}

// appendSurrogate appends the three bytes that stand for a surrogate, which UTF-8 itself does
// not have. [utf8.AppendRune] would append U+FFFD instead.
func appendSurrogate(dst []byte, r rune) []byte {
	return append(dst, 0xed, 0x80|byte(r>>6)&0x3f, 0x80|byte(r)&0x3f)
}

// codeUnits returns how many UTF-16 code units a character takes.
func codeUnits(r rune) int {
	if r > 0xffff {
		return 2
	}
	return 1
}

// escaped returns the text with each unprintable character written as a \uXXXX escape, one for
// each UTF-16 code unit. It stops once it has written more than maxUnits code units, because
// what follows would be cut anyway.
func escaped(text string, maxUnits int) string {
	var out strings.Builder
	units := 0
	for len(text) > 0 && units <= maxUnits {
		r, size := decodeRune(text)
		text = text[size:]
		if !unprintable(r) {
			out.WriteRune(r)
			units += codeUnits(r)
			continue
		}
		if r > 0xffff {
			r -= 0x10000
			fmt.Fprintf(&out, `\u%04x\u%04x`, 0xd800+r>>10, 0xdc00+r&0x3ff)
			units += 12
			continue
		}
		fmt.Fprintf(&out, `\u%04x`, r)
		units += 6
	}
	return out.String()
}

// cut returns the text cut to at most maxUnits UTF-16 code units, with ... where it was cut. A
// cut never splits a character that takes two code units, and the ... is not counted.
func cut(text string, maxUnits int) string {
	units := 0
	for at, r := range text {
		units += codeUnits(r)
		if units > maxUnits {
			return text[:at] + "..."
		}
	}
	return text
}

// oneLine returns the text with each run of unprintable characters made one space, the spaces
// at either end removed, and the rest cut as cut does. It stops reading once it knows that the
// text runs past maxUnits.
func oneLine(text string, maxUnits int) string {
	var out []byte
	units := 0
	// Spaces wait here until another character follows them, so that none is left at the end.
	var waiting []rune
	inRun := false
	for len(text) > 0 {
		r, size := decodeRune(text)
		text = text[size:]
		space := unicode.Is(unicode.Zs, r)
		if unprintable(r) {
			if inRun {
				continue
			}
			inRun, space, r = true, true, ' '
		} else {
			inRun = false
		}
		if space {
			// More spaces than the limit holds would be cut anyway, so no more are kept.
			if len(out) > 0 && len(waiting) <= maxUnits {
				waiting = append(waiting, r)
			}
			continue
		}
		for _, next := range append(waiting, r) {
			units += codeUnits(next)
			if units > maxUnits {
				return string(out) + "..."
			}
			out = utf8.AppendRune(out, next)
		}
		waiting = waiting[:0]
	}
	return string(out)
}
