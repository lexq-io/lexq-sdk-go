package lexq

import (
	"strconv"
	"strings"
)

// numberEnd returns how many bytes at the start of text form a JSON number, or 0 when it does
// not start with one.
func numberEnd[T string | []byte](text T) int {
	at := 0
	if at < len(text) && text[at] == '-' {
		at++
	}
	whole := digitsEnd(text, at)
	if whole == at || text[at] == '0' && whole > at+1 {
		return 0
	}
	at = whole
	if at < len(text) && text[at] == '.' {
		fraction := digitsEnd(text, at+1)
		if fraction == at+1 {
			return 0
		}
		at = fraction
	}
	if at < len(text) && (text[at] == 'e' || text[at] == 'E') {
		start := at + 1
		if start < len(text) && (text[start] == '+' || text[start] == '-') {
			start++
		}
		exponent := digitsEnd(text, start)
		if exponent == start {
			return 0
		}
		at = exponent
	}
	return at
}

// digitsEnd returns the index of the first byte from at on that is not an ASCII digit.
func digitsEnd[T string | []byte](text T, at int) int {
	for at < len(text) && text[at] >= '0' && text[at] <= '9' {
		at++
	}
	return at
}

// wholeNumber returns the value of a JSON number that is whole and fits in 64 bits, such as 3,
// 3.0, or 3e2. It never writes an exponent out as zeros before it knows that the number fits,
// so 1e999999999 takes no longer than 3.
func wholeNumber(text string) (int64, bool) {
	magnitude, negative := strings.CutPrefix(text, "-")
	mantissa, exponent := magnitude, "0"
	if at := strings.IndexAny(magnitude, "eE"); at >= 0 {
		mantissa, exponent = magnitude[:at], magnitude[at+1:]
	}
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		return 0, true
	}
	power, err := strconv.ParseInt(exponent, 10, 32)
	if err != nil {
		// No number of at most maxResponseNumberLength characters with such an exponent fits.
		return 0, false
	}
	significant := strings.TrimRight(digits, "0")
	zeros := power - int64(len(fraction)) + int64(len(digits)-len(significant))
	if zeros < 0 || int64(len(significant))+zeros > 19 {
		return 0, false
	}
	written := significant + strings.Repeat("0", int(zeros))
	if negative {
		written = "-" + written
	}
	value, err := strconv.ParseInt(written, 10, 64)
	return value, err == nil
}
