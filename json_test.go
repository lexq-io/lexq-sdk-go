package lexq

import (
	"encoding/json"
	"math"
	"math/big"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"
)

// levels returns lists, or maps, that nest the given number of levels.
func levels(count int, wrap func(any) any) any {
	value := wrap(nil)
	for range count - 1 {
		value = wrap(value)
	}
	return value
}

func inList(value any) any { return []any{value} }

func inMap(value any) any { return map[string]any{"a": value} }

func TestWhatGoesOut(t *testing.T) {
	type (
		tier   string
		amount float64
		flags  map[tier]bool
	)
	one, text := 1, "s"
	shared := []any{1}
	own := []any{1, nil}
	own[1] = own[:1]
	var nilInt *int
	var nilBig *big.Int
	for name, test := range map[string]struct {
		value any
		want  string
	}{
		"null":                               {nil, `null`},
		"bools":                              {[]bool{true, false}, `[true,false]`},
		"integers":                           {[]any{-7, int8(-8), int16(16), int32(32), int64(math.MinInt64), uint(1), uint8(8), uint16(16), uint32(32), uint64(math.MaxUint64)}, `[-7,-8,16,32,-9223372036854775808,1,8,16,32,18446744073709551615]`},
		"float64":                            {[]float64{0.1, 100, 150000, 0.000001, 0.0000001, 1e20, 1e21, 2e23, 5e-324, math.MaxFloat64, math.Copysign(0, -1)}, `[0.1,100,150000,0.000001,1e-7,100000000000000000000,1e+21,2e+23,5e-324,1.7976931348623157e+308,-0]`},
		"float32":                            {[]float32{0.1, 16777216, 1e-7}, `[0.1,16777216,1e-7]`},
		"json.Number":                        {[]any{json.Number("1.50"), json.Number("1E+400"), json.Number("-0.00"), json.Number("1234567890123456789012345678901234.567890")}, `[1.50,1E+400,-0.00,1234567890123456789012345678901234.567890]`},
		"big.Int":                            {[]any{new(big.Int).Lsh(big.NewInt(1), 100), *big.NewInt(-5)}, `[1267650600228229401496703205376,-5]`},
		"types defined by the caller":        {[]any{tier("gold"), amount(1.5), flags{"b": true, "a": false}}, `["gold",1.5,{"a":false,"b":true}]`},
		"pointers":                           {[]any{&one, &text, nilInt, nilBig}, `[1,"s",null,null]`},
		"a pointer to json.Number":           {ptr(json.Number("1.50")), `1.50`},
		"a duration":                         {time.Second, `1000000000`},
		"nil slices and maps":                {[]any{[]string(nil), map[string]int(nil)}, `[[],{}]`},
		"slices, arrays, and maps":           {[]any{[]string{"a"}, [2]int{1, 2}, map[string]int{"b": 2, "a": 1}}, `[["a"],[1,2],{"a":1,"b":2}]`},
		"a map[any]any with string keys":     {map[any]any{"b": 1, "a": nil}, `{"a":null,"b":1}`},
		"the same list twice":                {[]any{shared, shared}, `[[1],[1]]`},
		"a text that holds a number":         {"150000", `"150000"`},
		"a list longer than LexQ takes":      {make([]int, 1001), "[" + strings.Repeat("0,", 1000) + "0]"},
		"a text longer than LexQ takes":      {strings.Repeat("a", 4097), `"` + strings.Repeat("a", 4097) + `"`},
		"a key longer than LexQ takes":       {map[string]int{strings.Repeat("k", 257): 1}, `{"` + strings.Repeat("k", 257) + `":1}`},
		"more digits than LexQ takes":        {json.Number(strings.Repeat("9", 35) + "." + strings.Repeat("9", 35)), strings.Repeat("9", 35) + "." + strings.Repeat("9", 35)},
		"a list that holds its own start":    {own, `[1,[1]]`},
		"what JSON escapes":                  {"\"\\/\b\f\n\r\t\x00\x1f\x7f", `"\"\\/\b\f\n\r\t\u0000\u001f` + "\x7f\""},
		"characters outside ASCII":           {"é€😀\u2028\u2029<>&", "\"é€😀\u2028\u2029<>&\""},
		"unpaired surrogates":                {"a\xed\xa0\x80b\xed\xbf\xbf", `"a\ud800b\udfff"`},
		"a low surrogate before a high one":  {"\xed\xb0\x80\xed\xa0\x80", `"\udc00\ud800"`},
		"an unpaired surrogate in a key":     {map[string]any{"k\xed\xa0\x80": 1}, `{"k\ud800":1}`},
		"U+FFFD, which no byte was lost for": {"\ufffd", "\"\ufffd\""},
		"lists at the nesting limit":         {levels(30, inList), strings.Repeat("[", 30) + "null" + strings.Repeat("]", 30)},
		"objects at the nesting limit":       {levels(30, inMap), strings.Repeat(`{"a":`, 30) + "null" + strings.Repeat("}", 30)},
	} {
		t.Run(name, func(t *testing.T) {
			body, refused := writeBody(map[string]any{"v": test.value}, nil)
			if refused != nil {
				t.Fatal(refused)
			}
			if got, want := string(body), `{"facts":{"v":`+test.want+`}}`; got != want {
				t.Errorf("got  %s\nwant %s", got, want)
			}
		})
	}
}

func ptr[T any](value T) *T { return &value }

func TestWhatIsRefused(t *testing.T) {
	type record struct{ A int }
	list := []any{nil}
	list[0] = list
	object := map[string]any{}
	object["b"] = object
	var pointer any
	pointer = &pointer
	const deep = "would nest the request body more than 32 levels deep"
	for want, facts := range map[string]map[string]any{
		"facts.v is NaN, which JSON cannot carry":                                                                  {"v": math.NaN()},
		"facts.v is Infinity, which JSON cannot carry":                                                             {"v": float32(math.Inf(1))},
		"facts.v is -Infinity, which JSON cannot carry":                                                            {"v": math.Inf(-1)},
		"facts.v is a json.Number that does not hold a JSON number":                                                {"v": json.Number("01")},
		"facts.w[0] is a json.Number that does not hold a JSON number":                                             {"w": []json.Number{""}},
		"facts.v has type lexq.record, which the client does not send":                                             {"v": record{1}},
		"facts.p has type lexq.record, which the client does not send":                                             {"p": &record{1}},
		"facts.v has type time.Time, which the client does not send":                                               {"v": time.Now()},
		"facts.p has type *time.Time, which the client does not send":                                              {"p": ptr(time.Now())},
		"facts.v has type []uint8, which the client does not send":                                                 {"v": []byte("secret")},
		"facts.v has type [2]uint8, which the client does not send":                                                {"v": [2]byte{1, 2}},
		"facts.v has type " + reflect.TypeFor[json.RawMessage]().String() + ", which the client does not send":     {"v": json.RawMessage(`"secret"`)},
		"facts.v has type netip.Addr, which the client does not send":                                              {"v": netip.MustParseAddr("192.0.2.1")},
		"facts.v has type *big.Float, which the client does not send":                                              {"v": big.NewFloat(1)},
		"facts.v has type *big.Rat, which the client does not send":                                                {"v": big.NewRat(1, 3)},
		"facts.v has type complex128, which the client does not send":                                              {"v": 1i},
		"facts.v has type chan int, which the client does not send":                                                {"v": make(chan int)},
		"facts.v has type func(), which the client does not send":                                                  {"v": func() {}},
		"facts.v has type uintptr, which the client does not send":                                                 {"v": uintptr(1)},
		"facts.v has type lexq.cents, which the client does not send":                                              {"v": cents(1)},
		"facts.l[1] has type lexq.code, which the client does not send":                                            {"l": []any{1, code("secret")}},
		"facts.v has a type the client does not send":                                                              {"v": struct{ é int }{1}},
		"facts.v has a key that is not a string, which JSON cannot carry":                                          {"v": map[int]string{1: "secret"}},
		"facts.any has a key that is not a string, which JSON cannot carry":                                        {"any": map[any]any{"a": 1, 2: "secret"}},
		"facts.nil has a key that is not a string, which JSON cannot carry":                                        {"nil": map[any]any{nil: 1}},
		"facts.own has a key that is not a string, which JSON cannot carry":                                        {"own": map[any]any{code("a"): 1}},
		"facts.v holds bytes that are not UTF-8, which JSON cannot carry":                                          {"v": "secret\xff"},
		"facts.k� holds bytes that are not UTF-8, which JSON cannot carry":                                         {"k\xff": 1},
		"facts.v holds a high surrogate followed by a low one, which LexQ reads as one character":                  {"v": "\xed\xa0\xbd\xed\xb8\x80"},
		"facts.l[0] contains itself, which JSON cannot carry":                                                      {"l": list},
		"facts.o.b contains itself, which JSON cannot carry":                                                       {"o": object},
		"facts.v contains itself, which JSON cannot carry":                                                         {"v": pointer},
		"facts.v" + strings.Repeat("[0]", 30) + " " + deep:                                                         {"v": levels(31, inList)},
		"facts.v" + strings.Repeat(".a", 30) + " " + deep:                                                          {"v": levels(31, inMap)},
		"facts.a\\u000ab\\u202e\\udb40\\udc41.c[1] is NaN, which JSON cannot carry":                                {"a\nb\u202e\U000e0041": map[string]any{"c": []any{1, math.NaN()}}},
		"facts." + strings.Repeat("k", 294) + "... is NaN, which JSON cannot carry":                                {strings.Repeat("k", 295): math.NaN()},
		"facts." + strings.Repeat("k", 293) + "... holds bytes that are not UTF-8, which JSON cannot carry":        {strings.Repeat("k", 293) + "😀\xff": 1},
		"facts." + strings.Repeat("k", 288) + "\\u000a... holds bytes that are not UTF-8, which JSON cannot carry": {strings.Repeat("k", 288) + "\n\xff": 1},
		"facts." + strings.Repeat("k", 290) + "\\u00... holds bytes that are not UTF-8, which JSON cannot carry":   {strings.Repeat("k", 290) + "\n\xff": 1},
		// The path of a value does not hold the keys that came before it.
		"facts.c.b is NaN, which JSON cannot carry": {"a": map[string]any{"x": 1}, "b": []any{1}, "c": map[string]any{"a": 1, "b": math.NaN()}},
	} {
		body, refused := writeBody(facts, nil)
		if refused == nil {
			t.Errorf("the client wrote %s, want %s", body, want)
		} else if refused.message != want {
			t.Errorf("got  %s\nwant %s", refused.message, want)
		}
	}
	if _, refused := writeBody(nil, map[string]any{"a": math.NaN()}); refused == nil || refused.message != "contexts.a is NaN, which JSON cannot carry" {
		t.Errorf("got %v", refused)
	}
	for _, text := range []string{"1.", ".5", "-", "+1", "1e", "0x10", "NaN", "Infinity", " 1", "1 ", "1,000", "\u0661"} {
		if body, refused := writeBody(map[string]any{"v": json.Number(text)}, nil); refused == nil {
			t.Errorf("the json.Number %q went out as %s", text, body)
		}
	}
}

func TestTheContextsGoOutAsTheFactsDo(t *testing.T) {
	facts := map[string]any{"trafficKey": "k"}
	body, refused := writeBody(facts, map[string]any{"b": levels(30, inList), "a": nil})
	if want := `{"facts":{"trafficKey":"k"},"contexts":{"a":null,"b":` + strings.Repeat("[", 30) + "null" + strings.Repeat("]", 30) + "}}"; refused != nil || string(body) != want {
		t.Errorf("got %s and %v, want %s", body, refused, want)
	}
	// LexQ ignores a trafficKey in the facts, and the client leaves it there.
	if body, refused = writeBody(facts, nil); refused != nil || string(body) != `{"facts":{"trafficKey":"k"}}` {
		t.Errorf("without contexts, the facts went out as %s and %v", body, refused)
	}
	_, refused = writeBody(facts, map[string]any{"b": levels(31, inList)})
	if want := "contexts.b" + strings.Repeat("[0]", 30) + " would nest the request body more than 32 levels deep"; refused == nil || refused.message != want {
		t.Errorf("got %v, want %s", refused, want)
	}
}

// cents and code write themselves, but only through a pointer. encoding/json writes a value of
// these types by its kind when it cannot take its address.
type (
	cents int64
	code  string
)

func (*cents) MarshalJSON() ([]byte, error) { return []byte(`"0.01"`), nil }
func (*code) MarshalText() ([]byte, error)  { return []byte("hidden"), nil }

func TestWhatIsRead(t *testing.T) {
	number := func(text string) json.Number { return json.Number(text) }
	for body, want := range map[string]any{
		` {"a" : [ true , false , null , "s" , { } ] , "b" : [ ] } ` + "\t\r\n":               map[string]any{"a": []any{true, false, nil, "s", map[string]any{}}, "b": []any{}},
		`[1.50,-0,-0.0,0.0000001,1e-07,1E+400,1234567890123456789012345678901234.567890]`:     []any{number("1.50"), number("-0"), number("-0.0"), number("0.0000001"), number("1e-07"), number("1E+400"), number("1234567890123456789012345678901234.567890")},
		`"q\"b\\s\/\b\f\n\r\t\u0041\u00e9"`:                                                   "q\"b\\s/\b\f\n\r\tAé",
		`"\ud83d\uDE00 😀` + "\x7f\u2028" + `"`:                                                "😀 😀\x7f\u2028",
		`["\uD800","a\uDC00b","\ud800\ud83d\ude00","\udc00\ud800","\ud800\u0041","\ud800\n"]`: []any{"\xed\xa0\x80", "a\xed\xb0\x80b", "\xed\xa0\x80😀", "\xed\xb0\x80\xed\xa0\x80", "\xed\xa0\x80A", "\xed\xa0\x80\n"},
		`{"a":1,"b":2,"a":3}`:                     map[string]any{"a": number("3"), "b": number("2")},
		`{"":1,"__proto__":{"a":1},"@class":"x"}`: map[string]any{"": number("1"), "__proto__": map[string]any{"a": number("1")}, "@class": "x"},
		`"\u0000"`: "\x00",
	} {
		if got, err := readJSON([]byte(body)); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s gave %#v and %v, want %#v", body, got, err, want)
		}
	}
}

func TestWhatIsNotJSON(t *testing.T) {
	for _, body := range []string{
		"", " ", "{", "[", "[1,]", `{"a":1,}`, `{"a" 1}`, `{"a":}`, "{a:1}", `{"a":1 "b":2}`, "[1 2]", "{} {}", "[1]]", `{"a":1}x`,
		"01", "-01", "1.", ".5", "+1", "1e", "1e+", "-", "- 1", "0x1", "1_000", "NaN", "Infinity", "-Infinity", "tru", "nul", "True",
		`"unterminated`, `"\`, `"\x"`, `"\u12G4"`, `"\u123"`, `"\u+123"`, `"\u-123"`, `"\u0x12"`, `"\u1_23"`, `"\u٣٣"`, "\"a\x01\"", "\"a\nb\"", "'a'",
		"\ufeff{}", "\xc3\x28", "\"\xed\xa0\x80\"", "\"\xc0\xaf\"", "\"\xff\"", "\u00a0{}", "/**/{}",
	} {
		if got, err := readJSON([]byte(body)); err != errNotJSON {
			t.Errorf("%q gave %#v and %v", body, got, err)
		}
	}
}

func TestTheLimitsOfAResponse(t *testing.T) {
	for _, brackets := range [][2]string{{"[", "]"}, {`{"a":`, "}"}} {
		if _, err := readJSON([]byte(strings.Repeat(brackets[0], 512) + "1" + strings.Repeat(brackets[1], 512))); err != nil {
			t.Errorf("512 levels of %s gave %v", brackets[0], err)
		}
		if _, err := readJSON([]byte(strings.Repeat(brackets[0], 513) + "1" + strings.Repeat(brackets[1], 513))); err != errTooDeep {
			t.Errorf("513 levels of %s gave %v", brackets[0], err)
		}
	}
	for _, number := range []string{strings.Repeat("9", 10000), "-1." + strings.Repeat("5", 9993) + "e+10"} {
		if got, err := readJSON([]byte("[" + number + "]")); err != nil || got.([]any)[0] != json.Number(number) {
			t.Errorf("a number of 10,000 characters gave %v", err)
		}
		if _, err := readJSON([]byte("[" + number + "0]")); err != errLongNumber {
			t.Errorf("a number of 10,001 characters gave %v", err)
		}
	}
	// In a string, brackets and digits count toward neither limit.
	text := strings.Repeat(`[{\"`, 513) + strings.Repeat("9", 10001)
	if got, err := readJSON([]byte(`"` + text + `"`)); err != nil || got != strings.ReplaceAll(text, `\"`, `"`) {
		t.Errorf("a string of brackets and digits gave %v", err)
	}
}

func TestWhatWasReadGoesOutUnchanged(t *testing.T) {
	const values = `{"a":[1.50,-0,1E+400,1e-7,1234567890123456789012345678901234.567890,true,null],"é😀":{"s":"\ud800\"\u0001"}}`
	read, err := readJSON([]byte(values))
	if err != nil {
		t.Fatal(err)
	}
	body, refused := writeBody(read.(map[string]any), nil)
	if refused != nil || string(body) != `{"facts":`+values+`}` {
		t.Errorf("got %s and %v, want the facts %s", body, refused, values)
	}
}

func TestWholeNumbers(t *testing.T) {
	for text, want := range map[string]int64{
		"0": 0, "-0": 0, "0.00": 0, "0e999999999": 0, "3": 3, "3.0": 3, "3.00e0": 3, "3e2": 300, "300e-2": 3, "0.003e3": 3, "-12.50e1": -125,
		"9223372036854775807": math.MaxInt64, "-9223372036854775808": math.MinInt64, "9.223372036854775807e18": math.MaxInt64, "1000000000000000000": 1e18,
		"0.0000000000000000000000001e25": 1, "1" + strings.Repeat("0", 5000) + "e-5000": 1,
	} {
		if got, ok := wholeNumber(text); !ok || got != want {
			t.Errorf("%.40s gave %d and %v, want %d", text, got, ok, want)
		}
	}
	for _, text := range []string{"0.5", "1e-1", "12.34e1", "9223372036854775808", "-9223372036854775809", "1e19", "1e999999999", "1e-999999999", "1e99999999999999999999", "1e-99999999999999999999"} {
		if got, ok := wholeNumber(text); ok {
			t.Errorf("%s gave %d", text, got)
		}
	}
}
