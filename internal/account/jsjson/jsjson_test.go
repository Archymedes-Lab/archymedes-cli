package jsjson

import (
	"encoding/json"
	"math"
	"math/rand"
	"reflect"
	"testing"
)

// Vectors are what node prints for JSON.stringify(JSON.parse(input)).
func TestStringifyMatchesJavaScript(t *testing.T) {
	cases := [][2]string{
		{`{"b":1,"a":2}`, `{"b":1,"a":2}`},
		{` { "a" : [ 1 , 2.0 , 1e2 ] } `, `{"a":[1,2,100]}`},
		{`{"a":"<\/script>&A "}`, "{\"a\":\"</script>&A \"}"},
		{`{"a":"\u0001\n\t\"\\"}`, `{"a":"\u0001\n\t\"\\"}`},
		{`{"z":1,"2":1,"1":1,"a":1,"01":1}`, `{"1":1,"2":1,"z":1,"a":1,"01":1}`},
		{`{"a":1,"b":2,"a":3}`, `{"a":3,"b":2}`},
		{`[1e21,1e-7,123456789012345678901234567890,0.000001,-0,1.5e-7,12345678901234567890]`, `[1e+21,1e-7,1.2345678901234568e+29,0.000001,0,1.5e-7,12345678901234567000]`},
		{`{"a":{},"b":[],"c":null,"d":true,"e":false}`, `{"a":{},"b":[],"c":null,"d":true,"e":false}`},
		{`"é😀"`, `"é😀"`},
	}
	for _, c := range cases {
		v, err := Parse(c[0])
		if err != nil {
			t.Fatalf("%s: %v", c[0], err)
		}
		if got := Stringify(v, ""); got != c[1] {
			t.Errorf("%s\n got %s\nwant %s", c[0], got, c[1])
		}
	}
}

func TestIndentMatchesJavaScript(t *testing.T) {
	v, _ := Parse(`{"a":[1,{"b":[]}],"c":{}}`)
	want := "{\n  \"a\": [\n    1,\n    {\n      \"b\": []\n    }\n  ],\n  \"c\": {}\n}"
	if got := Stringify(v, "  "); got != want {
		t.Errorf("got %s", got)
	}
}

func TestParseRefusesWhatJSONParseRefuses(t *testing.T) {
	for _, bad := range []string{"", "{", `{"a":1} x`, `{"a":1}{"b":2}`, `{a:1}`, `[1,]`, `nope`, `{"a" 1}`, `[1 2]`} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

// A value written and read back is the same value, and writing is a fixed point: for arbitrary
// payloads, which is what lets a frame cross the relay unchanged.
func TestRoundTripForArbitraryValues(t *testing.T) {
	r := rand.New(rand.NewSource(20261202))
	for i := 0; i < 2000; i++ {
		v := randomValue(r, 4)
		text := Stringify(v, "")
		back, err := Parse(text)
		if err != nil {
			t.Fatalf("%s: %v", text, err)
		}
		if again := Stringify(back, ""); again != text {
			t.Fatalf("not a fixed point:\n%s\n%s", text, again)
		}
		// encoding/json agrees on what the text means.
		var a, b any
		if err := json.Unmarshal([]byte(text), &a); err != nil {
			t.Fatalf("encoding/json refuses %s: %v", text, err)
		}
		_ = json.Unmarshal([]byte(Stringify(back, "  ")), &b)
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("meaning changed: %s", text)
		}
	}
}

func randomValue(r *rand.Rand, depth int) any {
	n := r.Intn(7)
	if depth == 0 && n >= 5 {
		n = r.Intn(5)
	}
	switch n {
	case 0:
		return nil
	case 1:
		return r.Intn(2) == 0
	case 2:
		switch r.Intn(4) {
		case 0:
			return float64(r.Intn(1000) - 500)
		case 1:
			return r.NormFloat64() * math.Pow(10, float64(r.Intn(60)-30))
		case 2:
			return float64(r.Int63())
		}
		return r.Float64()
	case 3, 4:
		return randomString(r)
	case 5:
		list := []any{}
		for i := r.Intn(4); i > 0; i-- {
			list = append(list, randomValue(r, depth-1))
		}
		return list
	}
	o := NewObject()
	for i := r.Intn(4); i > 0; i-- {
		o.Set(randomString(r), randomValue(r, depth-1))
	}
	return o
}

func randomString(r *rand.Rand) string {
	alphabet := []rune("ab01 \"\\/<>&\n\t\u0001 é😀{}[]:,")
	out := make([]rune, r.Intn(8))
	for i := range out {
		out[i] = alphabet[r.Intn(len(alphabet))]
	}
	return string(out)
}
