package store

import "errors"

// TextVersion names the text a block row held when it was read: the title and
// the content by its content_hash (contentHashHex), the two fields background
// work sends to a model. A result computed from them is written only while the
// block still holds that version (issue #452). Tags, metadata and the other
// columns are not part of it, and neither is updated_at: a write of them voids
// no result, and a transaction's start says nothing about the order the texts
// landed in.
type TextVersion struct{ Title, ContentHash string }

// TextVersionOf is the version of a block that holds title and content.
func TextVersionOf(title, content string) TextVersion {
	return TextVersion{Title: title, ContentHash: contentHashHex(content)}
}

// ErrTextChanged: a block no longer holds the title and content the result to
// be written was computed from; nothing was written.
var ErrTextChanged = errors.New("store: the block's title or content changed since it was read")
