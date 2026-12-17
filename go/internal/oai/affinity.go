package oai

import (
	"crypto/sha256"
	"encoding/hex"
)

// conversationAffinity is the prompt-cache affinity key of a chat request
// (backends.WithAffinity, balance.md §2.4): the consumer and a hash of the
// messages up to and including the first user message — the part of a
// conversation every later turn repeats byte for byte (system prompt and
// opening question), so all turns of one conversation home on the same row
// among equal rows while it has room. "" when the messages do not read as
// an array or the consumer is unknown. The key is hashed and never leaves
// the process.
//
// It scans the raw bytes in place — no decoder, no copy of a message — so a
// request with a large system prompt allocates nothing beyond the hash
// state (the route's heap gate measures every byte a request allocates).
func conversationAffinity(consumerID string, messages []byte) string {
	if consumerID == "" {
		return ""
	}
	i := skipSpace(messages, 0)
	if i >= len(messages) || messages[i] != '[' {
		return ""
	}
	h := sha256.New()
	i++
	for n := 0; n < maxAffinityMessages; n++ {
		i = skipSpace(messages, i)
		if i >= len(messages) || messages[i] == ']' {
			break
		}
		end := elementEnd(messages, i)
		if end < 0 {
			return ""
		}
		elem := messages[i:end]
		h.Write(elem)
		h.Write([]byte{0})
		if roleIsUser(elem) {
			break
		}
		i = skipSpace(messages, end)
		if i < len(messages) && messages[i] == ',' {
			i++
		}
	}
	var sum [sha256.Size]byte
	return "v1-chat:" + consumerID + ":" + hex.EncodeToString(h.Sum(sum[:0])[:16])
}

// maxAffinityMessages bounds the leading messages the key reads: a request
// that opens with many non-user messages is keyed on its first few.
const maxAffinityMessages = 8

// elementEnd is the index after the JSON value starting at b[i] (an object,
// array, string or scalar), -1 when it does not end.
func elementEnd(b []byte, i int) int {
	depth, inStr := 0, false
	for j := i; j < len(b); j++ {
		c := b[j]
		switch {
		case inStr:
			switch c {
			case '\\':
				j++
			case '"':
				inStr = false
				if depth == 0 {
					return j + 1
				}
			}
		case c == '"':
			inStr = true
		case c == '{' || c == '[':
			depth++
		case c == '}' || c == ']':
			depth--
			if depth == 0 {
				return j + 1
			}
			if depth < 0 {
				return j
			}
		case depth == 0 && (c == ',' || c == ' ' || c == '\n' || c == '\t' || c == '\r'):
			return j
		}
	}
	if depth == 0 && !inStr && len(b) > i {
		return len(b)
	}
	return -1
}

// roleIsUser reports whether the message object elem has a top-level member
// "role" whose value is the string "user", both read as encoding/json reads
// them (escapes resolved; the last of repeated members counts): a role
// inside a content string or a nested object does not count. It walks the
// members in place (memberIter, cmpKeyName) and copies nothing.
func roleIsUser(elem []byte) bool {
	it, ok := newMemberIter(elem)
	if !ok {
		return false
	}
	user := false
	for {
		k, v, more := it.next()
		if !more {
			break
		}
		if cmpKeyName(k, "role") != 0 {
			continue
		}
		s, isString := stringContent(v)
		user = isString && cmpKeyName(s, "user") == 0
	}
	return user && !it.bad
}
