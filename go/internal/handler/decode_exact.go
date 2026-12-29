package handler

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
)

// decodeExact decodes raw, one JSON value and nothing behind it, into v, and
// refuses a field v does not have. The name counts by its bytes: json.Decoder's
// DisallowUnknownFields takes {"Class": …} for class (issue #536), and a caller
// that misspells a field that way is told so like any other. Everything else is
// decoded as encoding/json does, its error texts included.
func decodeExact(raw []byte, v any) error {
	return jsonv2.Unmarshal(raw, v, json.DefaultOptionsV1(),
		jsonv2.MatchCaseInsensitiveNames(false), jsonv2.RejectUnknownMembers(true))
}
