package forge

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// The mark goes and comes without a trace in the text, whatever the text ends in
// and whatever an edit in the browser does to the line ends; what somebody else
// wrote about a mark stays.
func TestAMarkLeavesTheTextAsItWas(t *testing.T) {
	const mark = "0b8f2a54-6d3e-4c1f-9a77-1c2d3e4f5a6b"
	for _, body := range []string{"", "text", "text\n", "text\n\n", "text\r\n", "\n", "a\r\nb", "ends in <!-- a comment -->", "a <!-- ctx:create " + mark + " --> b"} {
		marked := markedBody(body, mark)
		if got := withoutMark(marked); got != body {
			t.Errorf("%q came back as %q", body, got)
		}
		if got := marksIn(marked); !slices.Contains(got, mark) {
			t.Errorf("no mark in %q: %v", marked, got)
		}
		crlf := strings.ReplaceAll(strings.ReplaceAll(marked, "\r\n", "\n"), "\n", "\r\n")
		if got, want := withoutMark(crlf+"\r\n"), strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\n", "\r\n"); got != want {
			t.Errorf("%q, saved in a browser, came back as %q", body, got)
		}
		if raw, _ := json.Marshal(map[string]string{"body": marked}); !slices.Contains(marksIn(string(raw)), mark) {
			t.Errorf("no mark in the listing's %s", raw)
		}
	}
	if body := "text\r"; withoutMark(markedBody(body, mark)) != body {
		t.Errorf("%q came back as %q", body, withoutMark(markedBody(body, mark)))
	}
	for _, body := range []string{
		"<!-- ctx:create " + mark + " -->\nand more", // somebody wrote below it
		"<!-- ctx:create of something -->",
		"see ctx:create " + mark,
	} {
		if got := withoutMark(body); got != body {
			t.Errorf("%q lost its text: %q", body, got)
		}
	}
}
