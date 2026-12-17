package oai

import (
	"encoding/json"
	"runtime"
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

// The key costs no copy of a message: a 256 KiB system prompt allocates
// only the hash state and the key (the chat route's heap gate counts every
// byte a request allocates).
func TestConversationAffinityAllocatesNoMessageCopy(t *testing.T) {
	big := make([]byte, 256<<10)
	for i := range big {
		big[i] = 'a'
	}
	msgs := json.RawMessage(`[{"role":"system","content":"` + string(big) + `"},{"role":"user","content":"hi"}]`)
	var key string
	allocs := testing.AllocsPerRun(20, func() { key = conversationAffinity("c1", msgs) })
	if key == "" || allocs > 4 {
		t.Fatalf("key %q, %v allocations per call, want at most 4", key, allocs)
	}
	var ms1, ms2 runtime.MemStats
	runtime.ReadMemStats(&ms1)
	for i := 0; i < 10; i++ {
		_ = conversationAffinity("c1", msgs)
	}
	runtime.ReadMemStats(&ms2)
	if per := (ms2.TotalAlloc - ms1.TotalAlloc) / 10; per > 4096 {
		t.Fatalf("%d bytes allocated per call, want no copy of the 256 KiB message", per)
	}
}

// Escapes and nested content do not end an element early.
func TestConversationAffinityScansEscapes(t *testing.T) {
	a := json.RawMessage(`[{"role":"system","content":"x \"]}, {\"role\":\"user\" y"},{"role":"user","content":"q"}]`)
	b := json.RawMessage(`[{"role":"system","content":"x \"]}, {\"role\":\"user\" y"},{"role":"user","content":"q"},{"role":"assistant","content":"z"}]`)
	if ka, kb := conversationAffinity("c", a), conversationAffinity("c", b); ka == "" || ka != kb {
		t.Fatalf("escaped content changed the key: %q vs %q", ka, kb)
	}
}

// The first user message is found by its top-level "role" member, compared
// as encoding/json reads it (review of #646, T9): a content value "role"
// before the key, a nested object with a role, an escaped key or an escaped
// value no longer hide it — otherwise the key hashed the later turns too and
// moved with every turn.
func TestConversationAffinityReadsTheTopLevelRole(t *testing.T) {
	for _, first := range []string{
		`{"content":"role","role":"user"}`,
		`{"content":{"role":"system"},"role":"user"}`,
		`{"r\u006fle":"user","content":"q"}`,
		`{"role":"\u0075ser","content":"q"}`,
	} {
		turn1 := json.RawMessage(`[{"role":"system","content":"S"},` + first + `]`)
		turn2 := json.RawMessage(`[{"role":"system","content":"S"},` + first + `,{"role":"assistant","content":"a"},{"role":"user","content":"q2"}]`)
		if k1, k2 := conversationAffinity("c", turn1), conversationAffinity("c", turn2); k1 == "" || k1 != k2 {
			t.Errorf("first user message %s: the turns key apart (%q vs %q)", first, k1, k2)
		}
	}
	// A role named only inside content is no user message: the key reads on.
	sys := json.RawMessage(`[{"role":"system","content":"\"role\":\"user\""},{"role":"user","content":"q"}]`)
	sysOther := json.RawMessage(`[{"role":"system","content":"\"role\":\"user\""},{"role":"user","content":"other"}]`)
	if conversationAffinity("c", sys) == conversationAffinity("c", sysOther) {
		t.Error("a role inside a content string ended the key early")
	}
}
