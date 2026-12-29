// mark.go — the mark that says of an issue or a comment at the forge which draft
// it was created for (issue #839; store.MarkCreate has the draft's side).
//
// GitHub has no field for it and takes no idempotency key, so the mark stands in
// the body, in an HTML comment behind the text: GitHub shows none of it and gives
// it back with every listing. It names nothing but itself, a random UUID for each
// POST. Titles, texts and times do not say whose an entity is: two drafts can be
// alike, and somebody can have edited it since. An edit leaves the comment where
// it is, unless it is the comment that is deleted: such an entity is somebody
// else's as far as ctx can tell. The mark alone proves nothing the other way round:
// anybody can copy it (markedEntity.canBeOf).
package forge

import (
	"regexp"
	"strings"
)

// createMark is what a mark reads like, in a body and in the JSON of a listing,
// where the brackets around it can be escaped.
const createMark = `ctx:create ([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})`

var (
	createMarkRe = regexp.MustCompile(createMark)
	// bodyMarkRe is the mark as markedBody writes it. An edit in the browser
	// turns the line ends into CRLF, both of them: a lone CR before them is the
	// text's.
	bodyMarkRe = regexp.MustCompile(`(?:\r\n\r\n|\n\n|\r\n|\n)?<!-- ` + createMark + ` -->\s*$`)
)

// markedBody is body with mark behind it.
func markedBody(body, mark string) string {
	if body != "" {
		body += "\n\n"
	}
	return body + "<!-- ctx:create " + mark + " -->"
}

// withoutMark is body as it was before markedBody. A mark somebody wrote below or
// quoted stands in the text and stays there.
func withoutMark(body string) string {
	if !strings.Contains(body, "ctx:create ") {
		return body
	}
	return bodyMarkRe.ReplaceAllString(body, "")
}

// marksIn are the marks text names, wherever they stand.
func marksIn(text string) (marks []string) {
	for _, m := range createMarkRe.FindAllStringSubmatch(text, -1) {
		marks = append(marks, m[1])
	}
	return marks
}
