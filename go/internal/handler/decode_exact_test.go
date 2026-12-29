package handler

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDecodeExact(t *testing.T) {
	type spec struct {
		Class string `json:"class"`
		Limit *int   `json:"limit"`
	}
	for _, c := range []struct {
		in, refused string
	}{
		{`{"class":"wire","limit":3}`, ""},
		{`{}`, ""},
		{`{"Class":"wire"}`, `unknown field "Class"`},
		{`{"class":"wire","LIMIT":3}`, `unknown field "LIMIT"`},
		{`{"class":"wire","pages":3}`, `unknown field "pages"`},
		{`{"class":"wire"} {}`, "after top-level value"},
		{`{"limit":"3"}`, "cannot unmarshal string into Go struct field"},
		{``, "unexpected end of JSON input"},
	} {
		var s spec
		err := decodeExact([]byte(c.in), &s)
		switch {
		case c.refused == "" && err != nil:
			t.Errorf("%s: %v", c.in, err)
		case c.refused != "" && (err == nil || !strings.Contains(err.Error(), c.refused)):
			t.Errorf("%s: err = %v, want one with %q", c.in, err, c.refused)
		}
	}
}

// TestUnknownFieldsAreRefusedInOnePlace: json.Decoder's DisallowUnknownFields
// takes a field in another letter case, so no handler uses it.
func TestUnknownFieldsAreRefusedInOnePlace(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("reading the package: %v", err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(src), ".DisallowUnknownFields()") {
			t.Errorf("%s refuses unknown fields with json.Decoder; decodeExact holds the letter case as well", f)
		}
	}
}
