package oai

import (
	"encoding/json"
	"testing"
)

// Every turn of one conversation keys alike; another conversation, another
// consumer key apart.
func TestConversationAffinity(t *testing.T) {
	turn1 := json.RawMessage(`[{"role":"system","content":"S"},{"role":"user","content":"hello"}]`)
	turn2 := json.RawMessage(`[{"role":"system","content":"S"},{"role":"user","content":"hello"},{"role":"assistant","content":"hi"},{"role":"user","content":"more"}]`)
	other := json.RawMessage(`[{"role":"system","content":"S"},{"role":"user","content":"different"}]`)
	noSys1 := json.RawMessage(`[{"role":"user","content":"q"}]`)
	noSys2 := json.RawMessage(`[{"role":"user","content":"q"},{"role":"assistant","content":"a"},{"role":"user","content":"q2"}]`)

	k1, k2 := conversationAffinity("c1", turn1), conversationAffinity("c1", turn2)
	if k1 == "" || k1 != k2 {
		t.Fatalf("two turns of one conversation: %q vs %q", k1, k2)
	}
	if conversationAffinity("c1", other) == k1 {
		t.Fatal("another conversation got the same key")
	}
	if conversationAffinity("c2", turn1) == k1 {
		t.Fatal("another consumer got the same key")
	}
	if a, b := conversationAffinity("c1", noSys1), conversationAffinity("c1", noSys2); a == "" || a != b {
		t.Fatalf("without a system prompt: %q vs %q", a, b)
	}
	if conversationAffinity("", turn1) != "" || conversationAffinity("c1", json.RawMessage(`{}`)) != "" {
		t.Fatal("no consumer or no array must give no key")
	}
}
