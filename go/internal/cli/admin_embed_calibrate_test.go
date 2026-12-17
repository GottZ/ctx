package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestEmbedMigrationCalibrateSendsTheFile: `ctx admin embed-migration
// calibrate <model> --file <json>` sends the file's object as data.calibration
// as it stands (the server decodes it strictly), --file - reads stdin, and
// without --file only the model is sent (show). A file that is no JSON object
// is refused before a request.
func TestEmbedMigrationCalibrateSendsTheFile(t *testing.T) {
	rs := newRecordedServer(t, func(map[string]any) string {
		return `{"success":true,"written":true,"model":{"model_key":"harrier-oss-v1-0.6b","serving":false,"calibration":null}}`
	})
	const body = `{"guard":{"threshold_duplicate":0.995,"threshold_review":0.935,"types":{"issue":{"threshold_duplicate":0.99,"threshold_review":0.925}}},"source":"measured on the ctx corpus"}`
	path := filepath.Join(t.TempDir(), "calibration.json")
	if err := os.WriteFile(path, []byte(body+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"guard": map[string]any{"threshold_duplicate": 0.995, "threshold_review": 0.935,
			"types": map[string]any{"issue": map[string]any{"threshold_duplicate": 0.99, "threshold_review": 0.925}}},
		"source": "measured on the ctx corpus",
	}
	stdin := body
	for i, c := range []struct {
		args  []string
		stdin *string
		cal   bool
	}{
		{args: []string{"--file", path}, cal: true},
		{args: []string{"--file", "-"}, stdin: &stdin, cal: true},
		{args: nil},
	} {
		args := append([]string{"admin", "embed-migration", "calibrate", "harrier-oss-v1-0.6b"}, c.args...)
		if _, stderr, err := runCLI(t, c.stdin, args...); err != nil {
			t.Fatalf("ctx %v: %v (stderr %s)", args, err, stderr)
		}
		reqs := rs.requests()
		if len(reqs) != i+1 || reqs[i]["action"] != "embed-migration-calibrate" {
			t.Fatalf("ctx %v: requests %v", args, reqs)
		}
		data, _ := reqs[i]["data"].(map[string]any)
		cal, has := data["calibration"]
		if data["model_key"] != "harrier-oss-v1-0.6b" || has != c.cal || (c.cal && !reflect.DeepEqual(cal, want)) {
			t.Errorf("ctx %v: data %v", strings.Join(args, " "), data)
		}
	}
	for _, content := range []string{`[0.995, 0.935]`, `null`} {
		bad := filepath.Join(t.TempDir(), "bad.json")
		if err := os.WriteFile(bad, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := runCLI(t, nil, "admin", "embed-migration", "calibrate", "m", "--file", bad); err == nil || !strings.Contains(err.Error(), "not a JSON object") {
			t.Errorf("a file holding %s: %v, want a refusal", content, err)
		}
	}
	if n := len(rs.requests()); n != 3 {
		t.Errorf("requests after the refused file = %d, want 3 (none sent)", n)
	}
}

// TestEmbedMigrationCalibrateRendersTheValues: the terminal view names the
// model, whether it serves, the default and per-type thresholds (a type's
// missing value as the model default) and the source; a model without
// calibration says what that means.
func TestEmbedMigrationCalibrateRendersTheValues(t *testing.T) {
	var out bytes.Buffer
	if err := renderEmbedCalibration(&out, []byte(`{"success":true,"written":true,"model":{"model_key":"harrier-oss-v1-0.6b","serving":true,`+
		`"calibration":{"guard":{"threshold_duplicate":0.995,"threshold_review":0.935,"types":{"issue":{"threshold_duplicate":0.99},"archive":{"threshold_review":0.99}}},"source":"ctx corpus 2026-12-16"}}}`)); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"harrier-oss-v1-0.6b (serving) — calibration written", "guard: duplicate 0.995, review 0.935",
		"archive: duplicate (model default), review 0.99", "issue: duplicate 0.99, review (model default)", "source: ctx corpus 2026-12-16"} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q:\n%s", want, got)
		}
	}
	out.Reset()
	if err := renderEmbedCalibration(&out, []byte(`{"success":true,"written":false,"model":{"model_key":"m","serving":false,"calibration":null}}`)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "no calibration: a confirm onto this model is refused") {
		t.Errorf("uncalibrated output: %s", out.String())
	}
	// The server's warnings — a type name no row registers, a typo most
	// likely — reach the terminal (issue #651, point 16).
	out.Reset()
	if err := renderEmbedCalibration(&out, []byte(`{"success":true,"written":true,"model":{"model_key":"m","serving":false,`+
		`"calibration":{"guard":{"threshold_duplicate":0.99,"threshold_review":0.93,"types":{"isue":{"threshold_duplicate":0.98}}}}},`+
		`"warnings":["calibration.guard.types: no block type \"isue\" is registered — its values apply once one is"]}`)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `warning: calibration.guard.types: no block type "isue" is registered`) {
		t.Errorf("output drops the server's warning:\n%s", out.String())
	}
}

// TestTypesSetNamesTheDisplacedThresholds (issue #651, review L3 of point 2):
// a type write that restamped its row answers the thresholds it took off;
// the terminal view names them and where they went.
func TestTypesSetNamesTheDisplacedThresholds(t *testing.T) {
	var out bytes.Buffer
	if err := renderTypesSet(&out, []byte(`{"success":true,"type":{"name":"tuned","source":"tenant",`+
		`"displaced_thresholds":{"model":"qwen3-embedding-8b","threshold_duplicate":0.95,"threshold_review":0.9,"moved_to_calibration":false}}}`)); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "displaced thresholds of qwen3-embedding-8b: duplicate 0.95, review 0.9 — named here only") {
		t.Errorf("output: %s", got)
	}
	out.Reset()
	if err := renderTypesSet(&out, []byte(`{"success":true,"type":{"name":"plain","source":"global"}}`)); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "set plain (global)\n" {
		t.Errorf("output without displaced thresholds: %q", got)
	}
}
