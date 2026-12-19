package embed

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// TestMeasureEmbedAnswerForms is the measurement of issue #680 that decides
// the form in which the call archive keeps an embedding answer: the raw
// answer as the wire carried it (the default), or a float32 form of its
// vectors. It reads a captured answer of the serving embedding model from
// CTX_EMBED_WIRE_DIR (<name>.resp.json, an OpenAI-wire answer of a batch of
// synthetic texts; nothing of it enters the repository) and is skipped
// without it. Per answer, and for the answer of one text derived from it
// (the answer's frame with its first entry; the usage numbers differ by a
// few bytes from a real single answer), it reports the raw bytes, the bytes
// zstd makes of them with the recorder's encoder settings, the float32 form
// (four bytes per component) with and without zstd, and whether the float32
// form replays to the same decoded vector on both read paths: the internal
// one (Embed, EmbedBatch: the components decoded as float64, cut to
// TargetDims, normalized) and the gateway's (EmbedRaw: decoded as float32).
//
//	CTX_EMBED_WIRE_DIR=… go test ./internal/embed/ -run TestMeasureEmbedAnswerForms -count=1 -v
func TestMeasureEmbedAnswerForms(t *testing.T) {
	dir := os.Getenv("CTX_EMBED_WIRE_DIR")
	if dir == "" {
		t.Skip("CTX_EMBED_WIRE_DIR not set")
	}
	paths, err := filepath.Glob(filepath.Join(dir, "*.resp.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no *.resp.json in %s (%v)", dir, err)
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		single, err := singleOf(raw)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		for _, c := range []struct {
			name string
			raw  []byte
		}{{filepath.Base(p) + " (batch)", raw}, {filepath.Base(p) + " (one text, derived)", single}} {
			var as64 openAIEmbedResponse[float64]
			var as32 openAIEmbedResponse[float32]
			if err := json.Unmarshal(c.raw, &as64); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(c.raw, &as32); err != nil {
				t.Fatal(err)
			}
			var f32 bytes.Buffer
			components, inexact, dims := 0, 0, 0
			internalSame, gatewaySame := true, true
			for i, d := range as64.Data {
				dims = len(d.Embedding)
				v32 := as32.Data[i].Embedding
				widened := make([]float64, len(v32))
				for k, x := range d.Embedding {
					components++
					if float64(float32(x)) != x {
						inexact++
					}
					widened[k] = float64(v32[k])
					_ = binary.Write(&f32, binary.LittleEndian, math.Float32bits(v32[k]))
				}
				// The internal read: Embed and EmbedBatch normalize the
				// float64 components cut to TargetDims.
				if len(d.Embedding) >= TargetDims {
					a := l2Normalize(d.Embedding[:TargetDims])
					b := l2Normalize(widened[:TargetDims])
					for k := range a {
						if math.Float32bits(a[k]) != math.Float32bits(b[k]) {
							internalSame = false
						}
					}
				}
				// The gateway's read decodes float32: the float32 form is
				// that read by construction; checked against a second
				// decode of the float32 form's bytes.
				for k := range v32 {
					back := math.Float32frombits(binary.LittleEndian.Uint32(f32.Bytes()[4*(i*dims+k):]))
					if math.Float32bits(back) != math.Float32bits(v32[k]) {
						gatewaySame = false
					}
				}
			}
			rawZ := enc.EncodeAll(c.raw, nil)
			f32Z := enc.EncodeAll(f32.Bytes(), nil)
			t.Logf("%s: %d vector(s) of %d components | raw %d B (%.1f B/component), zstd %d B | float32 form %d B, zstd %d B | float64 form %d B",
				c.name, len(as64.Data), dims, len(c.raw), float64(len(c.raw))/float64(max(components, 1)), len(rawZ),
				f32.Len(), len(f32Z), 8*components)
			t.Logf("%s: components not exact in float32: %d of %d | float32 form replays the internal read bit for bit: %v | the gateway read: %v",
				c.name, inexact, components, internalSame, gatewaySame)
		}
	}
}

// singleOf is the answer of the first text of a batch answer: the batch's
// bytes with its data list cut to the list's first entry — everything before
// and after the list (the fields that follow it included) as it came. The
// list is found by reading the JSON, so whitespace around it is no matter.
func singleOf(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, os.ErrInvalid
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if key != "data" {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return nil, err
			}
			continue
		}
		if tok, err := dec.Token(); err != nil || tok != json.Delim('[') || !dec.More() {
			return nil, os.ErrInvalid
		}
		var entry json.RawMessage
		if err := dec.Decode(&entry); err != nil {
			return nil, err
		}
		first := dec.InputOffset() // just past the first entry
		for dec.More() {
			if err := dec.Decode(&entry); err != nil {
				return nil, err
			}
		}
		if tok, err := dec.Token(); err != nil || tok != json.Delim(']') {
			return nil, os.ErrInvalid
		}
		closing := dec.InputOffset() - 1 // the ']'
		out := append([]byte{}, raw[:first]...)
		return append(out, raw[closing:]...), nil
	}
	return nil, os.ErrInvalid
}
