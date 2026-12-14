package oai

// The reasoning views of the thinking request (thinking.go) against the base
// (rewrite_base_test.go, its map form of the views): every answer and every
// stream of the corpus below — the traces of SGLang, vLLM, OpenRouter, an
// engine that sends both names, nulls, non-strings, escapes, the usage's
// reasoning tokens in every form — in all four views, byte for byte; and as
// fuzz targets over any bytes.

import (
	"strings"
	"testing"
)

var allViews = [...]reasoningView{reasoningVerbatim, reasoningStrip, reasoningNormal, reasoningExcluded}

// viewChats are non-streamed answers with a trace.
var viewChats = []string{
	`{"choices":[{"index":0,"message":{"role":"assistant","content":"hi","reasoning_content":"T"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":5,"reasoning_tokens":4,"prompt_tokens_details":null}}`,
	`{"choices":[{"index":0,"message":{"role":"assistant","content":"hi","reasoning":"T"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":5,"completion_tokens_details":{"reasoning_tokens":4}}}`,
	`{"choices":[{"index":0,"message":{"role":"assistant","content":"hi","reasoning":"T","reasoning_details":[{"type":"reasoning.text","text":"T"}]},"finish_reason":"stop"}]}`,
	`{"choices":[{"index":0,"message":{"role":"assistant","content":"hi","reasoning_content":"A","reasoning":"B"},"finish_reason":"stop"}]}`,
	`{"choices":[{"index":0,"message":{"role":"assistant","content":"hi","reasoning_content":"T","reasoning":"T"},"finish_reason":"stop"}]}`,
	`{"choices":[{"index":0,"message":{"role":"assistant","content":"hi","reasoning_content":null,"reasoning":"T"}}]}`,
	`{"choices":[{"index":0,"message":{"role":"assistant","content":"hi","reasoning_content":"","reasoning":"T"}}]}`,
	`{"choices":[{"index":0,"message":{"role":"assistant","content":null,"reasoning_content":"<b>& \"q\"</b>"},"finish_reason":"length"}],"usage":{"reasoning_tokens":64,"completion_tokens":64}}`,
	`{"choices":[{"index":0,"message":{"role":"assistant","content":"hi","reasoning":{"x":1}}}]}`,
	`{"choices":[{"index":0,"message":{"role":"assistant","content":"hi","reasoning_content":"T","reasoning_content":"U"}}]}`,
	`{"choices":[{"index":0,"message":{"role":"assistant","content":"","reasoning_content":"T","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`,
	`{"choices":[{"index":0,"message":"no object"}]}`,
	`{"choices":[null,{"index":1,"message":{"reasoning_content":"T"}}]}`,
	`{"choices":[{"index":0,"message":{"content":"hi"}}],"usage":{"reasoning_tokens":0,"completion_tokens":1}}`,
	`{"choices":[{"index":0,"message":{"content":"hi"}}],"usage":{"reasoning_tokens":-3}}`,
	`{"choices":[{"index":0,"message":{"content":"hi"}}],"usage":{"reasoning_tokens":2.5}}`,
	`{"choices":[{"index":0,"message":{"content":"hi"}}],"usage":{"reasoning_tokens":"7"}}`,
	`{"choices":[{"index":0,"message":{"content":"hi"}}],"usage":{"reasoning_tokens":7,"completion_tokens_details":null}}`,
	`{"choices":[{"index":0,"message":{"content":"hi"}}],"usage":{"reasoning_tokens":7,"completion_tokens_details":{"accepted_prediction_tokens":0}}}`,
	`{"choices":[{"index":0,"message":{"content":"hi"}}],"usage":{"reasoning_tokens": 7 ,"reasoning_tokens":8}}`,
	`{"choices":[{"index":0,"message":{"content":"hi"}}],"usage":{"reasoning_tokens":99999999999999999999}}`,
}

// viewStreams are streams with a trace (each chunk an upstream frame).
var viewStreams = [][]string{
	{
		`{"choices":[{"index":0,"delta":{"role":"assistant","content":null,"reasoning_content":"TH","tool_calls":null},"logprobs":null,"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{"role":null,"content":null,"reasoning_content":"INK"},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{"content":"hello","reasoning_content":null},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":4,"reasoning_tokens":2}}`,
	},
	{
		`{"choices":[{"index":0,"delta":{"role":"assistant","reasoning":"T"}}]}`,
		`{"choices":[{"index":0,"delta":{"reasoning_details":[{"type":"reasoning.text","text":"T"}]}}]}`,
		`{"choices":[{"index":0,"delta":{"reasoning":"x","reasoning_content":"y"}}]}`,
		`{"choices":[{"index":0,"delta":{"content":"a"},"finish_reason":"stop"}],"usage":{"completion_tokens":3,"completion_tokens_details":{"reasoning_tokens":2}}}`,
	},
	{
		`{"choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"T"}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c","type":"function","function":{"name":"f","arguments":""}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`{"choices":[],"usage":{"reasoning_tokens":5,"completion_tokens_details":null}}`,
	},
}

// TestRewriteViewsAreTheBase runs the corpus in every view, non-streamed
// and streamed (with and without include_usage).
func TestRewriteViewsAreTheBase(t *testing.T) {
	for _, v := range allViews {
		for _, c := range viewChats {
			folgeSChatSameView(t, []byte(c), "", v)
		}
		for _, c := range folgeSChatCorpus() {
			folgeSChatSameView(t, []byte(c.upstream), c.lane, v)
		}
		for _, s := range viewStreams {
			cs := make([][]byte, len(s))
			for i, c := range s {
				cs[i] = []byte(c)
			}
			for _, inc := range []bool{true, false} {
				folgeSChunkSameView(t, cs, "chat", "", v, inc)
			}
		}
	}
}

func viewFuzzSeeds(f *testing.F) {
	for i, c := range viewChats {
		f.Add([]byte(c), []byte(nil), uint8(i), true)
	}
	for i, s := range viewStreams {
		for j := 0; j+1 < len(s); j++ {
			f.Add([]byte(s[j]), []byte(s[j+1]), uint8(i+j), j%2 == 0)
		}
	}
}

// FuzzRewriteChatViewsIsTheBase: any answer in any view (v mod 4).
func FuzzRewriteChatViewsIsTheBase(f *testing.F) {
	viewFuzzSeeds(f)
	f.Fuzz(func(t *testing.T, a, _ []byte, v uint8, _ bool) {
		folgeSChatSameView(t, a, "bulk", allViews[int(v)%len(allViews)])
	})
}

// FuzzRewriteChunkIntoViewsIsTheBase: any two chunks in any view.
func FuzzRewriteChunkIntoViewsIsTheBase(f *testing.F) {
	viewFuzzSeeds(f)
	f.Fuzz(func(t *testing.T, a, b []byte, v uint8, includeUsage bool) {
		folgeSChunkSameView(t, [][]byte{a, b}, "chat", "", allViews[int(v)%len(allViews)], includeUsage)
	})
}

// TestReasoningTokensJoinTheDetails: for a request to think, the engine's
// usage.reasoning_tokens joins a details object that lacks it, the other
// details kept; an object that has it, and every other view, stay as sent.
func TestReasoningTokensJoinTheDetails(t *testing.T) {
	up := []byte(`{"choices":[{"index":0,"message":{"content":"hi"}}],"usage":{"completion_tokens":9,"reasoning_tokens":7,"completion_tokens_details":{"accepted_prediction_tokens":0}}}`)
	for _, tc := range []struct {
		view reasoningView
		want string
	}{
		{reasoningNormal, `"completion_tokens_details":{"accepted_prediction_tokens":0,"reasoning_tokens":7}`},
		{reasoningExcluded, `"completion_tokens_details":{"accepted_prediction_tokens":0,"reasoning_tokens":7}`},
		{reasoningStrip, `"completion_tokens_details":{"accepted_prediction_tokens":0}`},
		{reasoningVerbatim, `"completion_tokens_details":{"accepted_prediction_tokens":0}`},
	} {
		out, err := rewriteChat(up, "chatcmpl-x", 1, "chat", "", tc.view)
		if err != nil || !strings.Contains(string(out), tc.want) {
			t.Errorf("view %d: %s (err %v), want %s", tc.view, out, err, tc.want)
		}
	}
	has := []byte(`{"choices":[{"index":0,"message":{"content":"hi"}}],"usage":{"reasoning_tokens":7,"completion_tokens_details":{"reasoning_tokens":5}}}`)
	if out, _ := rewriteChat(has, "chatcmpl-x", 1, "chat", "", reasoningNormal); !strings.Contains(string(out), `"completion_tokens_details":{"reasoning_tokens":5}`) {
		t.Errorf("an engine's own count was replaced: %s", out)
	}
}
