package oai

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// conversationAffinity is the prompt-cache affinity key of a chat request
// (backends.WithAffinity, balance.md §2.4): the consumer and a hash of the
// messages up to and including the first user message — the part of a
// conversation every later turn repeats byte for byte (system prompt and
// opening question), so all turns of one conversation home on the same row
// among equal rows while it has room. "" when the messages do not read as
// an array (the parse refuses such a request before a walk anyway) or the
// consumer is unknown. The key is hashed and never leaves the process.
func conversationAffinity(consumerID string, messages json.RawMessage) string {
	if consumerID == "" {
		return ""
	}
	dec := json.NewDecoder(bytes.NewReader(messages))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
		return ""
	}
	h := sha256.New()
	for n := 0; dec.More() && n < maxAffinityMessages; n++ {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return ""
		}
		h.Write(raw)
		h.Write([]byte{0})
		var m struct {
			Role string `json:"role"`
		}
		if json.Unmarshal(raw, &m) == nil && m.Role == "user" {
			break
		}
	}
	return "v1-chat:" + consumerID + ":" + hex.EncodeToString(h.Sum(nil)[:16])
}

// maxAffinityMessages bounds the leading messages the key reads: a request
// that opens with many non-user messages is keyed on its first few.
const maxAffinityMessages = 8
