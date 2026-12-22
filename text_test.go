package lexq

import (
	"strings"
	"testing"
)

func TestEscaped(t *testing.T) {
	for text, want := range map[string]string{
		"facts.items[3]":   "facts.items[3]",
		"é€😀":              "é€😀",
		"a\u00a0b":         "a\u00a0b",
		"a\nb":             `a\u000ab`,
		"\x00\t\x7f\u0085": `\u0000\u0009\u007f\u0085`,
		// A right-to-left override, a zero width space, a soft hyphen, and a byte order mark.
		"\u202e\u200b\u00ad\ufeff": `\u202e\u200b\u00ad\ufeff`,
		// A tag letter, which takes two UTF-16 code units.
		"\U000e0041": `\udb40\udc41`,
		// A code point that Unicode never assigns.
		"\ufdd0":                   `\ufdd0`,
		"\u2028\u2029":             `\u2028\u2029`,
		"\xed\xa0\x80\xed\xbf\xbf": `\ud800\udfff`,
	} {
		if got := escaped(text, 100); got != want {
			t.Errorf("%q gave %s, want %s", text, got, want)
		}
	}
}

func TestCut(t *testing.T) {
	for _, test := range []struct{ text, want string }{
		{"abc", "abc"},
		{"abcd", "abc..."},
		{"a😀", "a😀"},
		{"ab😀", "ab..."},
		{"😀😀", "😀..."},
		{"", ""},
	} {
		if got := cut(test.text, 3); got != test.want {
			t.Errorf("%q gave %q, want %q", test.text, got, test.want)
		}
		if got := oneLine(test.text, 3); got != test.want {
			t.Errorf("as one line, %q gave %q, want %q", test.text, got, test.want)
		}
	}
}

func TestOneLine(t *testing.T) {
	for _, test := range []struct {
		text  string
		limit int
		want  string
	}{
		{" a\r\n\u2028b\u202e c\x00 ", 100, "a b  c"},
		{"\x00\u00a0\u2003", 100, ""},
		{"a\xed\xa0\x80b", 100, "a b"},
		{"abc   ", 3, "abc"},
		{"a" + strings.Repeat(" ", 1000) + "b", 10, "a" + strings.Repeat(" ", 9) + "..."},
		{"a" + strings.Repeat("\x00 ", 1000) + "b", 10, "a" + strings.Repeat(" ", 9) + "..."},
	} {
		if got := oneLine(test.text, test.limit); got != test.want {
			t.Errorf("%.40q gave %q, want %q", test.text, got, test.want)
		}
	}
}
