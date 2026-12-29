package embed

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/httpx"
)

// wholeTap is an httpx.Tap that keeps its last attempt's copy and what Done
// said of it.
type wholeTap struct {
	copied         bytes.Buffer
	done, complete bool
}

func (w *wholeTap) Begin(context.Context, httpx.Wire, string, []byte) httpx.TapAttempt { return w }
func (*wholeTap) Failed(string)                                                        {}
func (*wholeTap) Sent([]httpx.SentRequest)                                             {}
func (w *wholeTap) Response(int, [][2]string) io.Writer                                { return &w.copied }
func (w *wholeTap) Done(_ int64, complete bool)                                        { w.done, w.complete = true, complete }

// TestEveryEmbedReaderMarksItsCopyWhole is llm's
// TestEveryAnswerReaderMarksItsCopyWhole for the two embed wires, each read
// by the internal path's decoder and by the gateway's raw answer: the server
// holds the end of the body back until the reader returned.
func TestEveryEmbedReaderMarksItsCopyWhole(t *testing.T) {
	vec := "[" + strings.TrimSuffix(strings.Repeat("0.5,-0.25,", TargetDims/2), ",") + "]"
	for _, wire := range []struct {
		protocol backends.Protocol
		answer   string
	}{
		{backends.ProtocolOllama, `{"embeddings":[` + vec + `],"prompt_eval_count":1}`},
		{backends.ProtocolOpenAI, `{"data":[{"index":0,"embedding":` + vec + `}],"usage":{"prompt_tokens":1}}`},
	} {
		for _, raw := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/raw=%v", wire.protocol, raw), func(t *testing.T) {
				tap := &wholeTap{}
				httpx.SetTap(tap)
				t.Cleanup(func() { httpx.SetTap(nil) })
				release := make(chan struct{})
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = io.WriteString(w, wire.answer)
					w.(http.Flusher).Flush()
					<-release
				}))
				defer srv.Close()
				defer close(release)
				row := backends.Backend{Name: "held", Host: srv.URL, Protocol: wire.protocol, ProviderClass: backends.ProviderGeneric, Model: "m"}
				var err error
				if raw {
					_, _, err = EmbedRaw(context.Background(), row, "m", []string{"x"}, TargetDims, 0)
				} else {
					_, _, err = Embed(context.Background(), row, "x", PrefixDocument)
				}
				if err != nil {
					t.Fatal(err)
				}
				if tap.copied.String() != wire.answer {
					t.Fatalf("the copy holds %d bytes, want the %d of the answer", tap.copied.Len(), len(wire.answer))
				}
				if !tap.done || !tap.complete {
					t.Errorf("done %v complete %v: the copy holds the whole answer and is recorded as not whole", tap.done, tap.complete)
				}
			})
		}
	}
}
