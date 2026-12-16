package cli

// PR #638 review (CodeRabbit, admin_embed_migration.go): `status --probe` on a
// terminal shows the probe's verdict and warning, or the probe's error.

import (
	"strings"
	"testing"
)

func TestEmbedMigrationStatusRendersTheProbe(t *testing.T) {
	ok := `{"success":true,"migration":{"id":"m1","status":"running","from_model":"a","to_model":"b","to_backend":"x",` +
		`"endpoint_probe":{"target_backend":"x","target_model":"b","reference_model":"a","distinct":true,"verdict":"cosine 0.41000 below 0.999: two models",` +
		`"unknown_name_answered":true,"warning":"x answers the model name \"ctx-probe-model-that-nobody-serves\""}}}`
	out := captureStdout(t, func() { _ = renderEmbedMigrationStatus([]byte(ok)) })
	for _, want := range []string{"two models", "nobody-serves"} {
		if !strings.Contains(out, want) {
			t.Errorf("status --probe output lacks %q:\n%s", want, out)
		}
	}
	failed := `{"success":true,"migration":{"id":"m1","status":"running","from_model":"a","to_model":"b","to_backend":"x",` +
		`"endpoint_probe_error":"embed-migration: endpoint probe: backend \"x\" is gone"}}`
	if out := captureStdout(t, func() { _ = renderEmbedMigrationStatus([]byte(failed)) }); !strings.Contains(out, "is gone") {
		t.Errorf("status --probe output lacks the probe error:\n%s", out)
	}
}

// TestEmbedMigrationStatusSanitizesWhatTheEndpointWrote: the probe's error
// carries the body an endpoint answered (embed.go keeps it through the error
// wrapping and the JSON), its verdict and warning name configured backends
// and models, and last_error the pause's text — none of it reaches the
// terminal with a control sequence (PR #638 review, CWE-150: an endpoint that
// answers 503 with ESC[2J erased the administrator's screen). The text around
// the sequence stays shown.
func TestEmbedMigrationStatusSanitizesWhatTheEndpointWrote(t *testing.T) {
	esc := `\u001b[2J`
	c1 := `\u009b31m`
	ok := `{"success":true,"migration":{"id":"m1","status":"paused","from_model":"a` + esc + `","to_model":"b","to_backend":"x` + c1 + `",` +
		`"last_error":"model guard: ` + esc + `paused","endpoint_probe":{"target_backend":"x","target_model":"b","reference_model":"a","distinct":true,` +
		`"verdict":"x` + esc + ` refuses \"a\" with 404","unknown_name_answered":true,"warning":"x` + c1 + ` answers the model name"}}}`
	failed := `{"success":true,"migration":{"id":"m1","status":"running","from_model":"a","to_model":"b","to_backend":"x",` +
		`"endpoint_probe_error":"embedmigration: endpoint probe: x does not answer \"b\": 503 ` + esc + `body after"}}`
	for _, c := range []struct {
		body string
		want []string
	}{
		{ok, []string{"refuses \"a\" with 404", "answers the model name", "paused"}},
		{failed, []string{"body after"}},
	} {
		out := captureStdout(t, func() { _ = renderEmbedMigrationStatus([]byte(c.body)) })
		if strings.ContainsAny(out, "\x1b\u009b") {
			t.Errorf("status output carries a control sequence: %q", out)
		}
		for _, want := range c.want {
			if !strings.Contains(out, want) {
				t.Errorf("status output lacks %q:\n%s", want, out)
			}
		}
	}
}

// TestEmbedMigrationStatusRendersEveryRowsProbe: status --probe shows the
// probe of every row that can supply the migration's vectors
// (endpoint_probes, to_backend first), each with its row's name.
func TestEmbedMigrationStatusRendersEveryRowsProbe(t *testing.T) {
	body := `{"success":true,"migration":{"id":"m1","status":"running","from_model":"a","to_model":"b","to_backend":"x",` +
		`"endpoint_probe":{"target_backend":"x","distinct":true,"verdict":"x refuses \"a\" with 400: the endpoint routes by name"},` +
		`"endpoint_probes":[{"target_backend":"x","distinct":true,"verdict":"x refuses \"a\" with 400: the endpoint routes by name"},` +
		`{"target_backend":"y\u001b[2J","distinct":true,"verdict":"cosine 0.41000 below 0.999: two models","warning":"y answers the model name"}]}}`
	out := captureStdout(t, func() { _ = renderEmbedMigrationStatus([]byte(body)) })
	for _, want := range []string{"endpoint_probe x:", "routes by name", "endpoint_probe y[2J:", "two models", "endpoint_probe y[2J warning:"} {
		if !strings.Contains(out, want) {
			t.Errorf("status --probe output lacks %q:\n%s", want, out)
		}
	}
	if strings.ContainsAny(out, "\x1b") {
		t.Errorf("status output carries a control sequence: %q", out)
	}
}

// TestEmbedMigrationRefusalsReachTheTerminalSanitized: a create or confirm
// the endpoint probe refuses comes back as the envelope's error, which
// carries what the endpoint answered; cobra writes it to the terminal
// (review of harrier wave 1c, finding 7). The confirm's answer names models
// and backends. Neither carries a control sequence any more.
func TestEmbedMigrationRefusalsReachTheTerminalSanitized(t *testing.T) {
	newRecordedServer(t, func(body map[string]any) string {
		if body["action"] == "embed-migration-create" {
			return `{"success":false,"error":"embedmigration: the endpoint probe could not be made: x does not answer \"b\": 503 \u001b[2Jbody after"}`
		}
		return `{"success":true,"id":"m","from_model":"a\u001b[31m","to_model":"b","flipped_backends":["x\u009b2J"],"gateway_aliases":[]}`
	})
	_, stderr, err := runCLI(t, nil, "admin", "embed-migration", "create", "--from", "a", "--to", "b", "--backend", "x")
	if err == nil || strings.ContainsAny(err.Error(), "\x1b\u009b") || !strings.Contains(err.Error(), "body after") {
		t.Errorf("create refusal = %q, want the reason without a control sequence", err)
	}
	if strings.ContainsAny(stderr, "\x1b\u009b") {
		t.Errorf("stderr carries a control sequence: %q", stderr)
	}
	out := captureStdout(t, func() {
		_ = renderConfirmTable([]byte(`{"success":true,"id":"m","from_model":"a\u001b[31m","to_model":"b","flipped_backends":["x\u009b2J"],"gateway_aliases":[]}`))
	})
	if strings.ContainsAny(out, "\x1b\u009b") || !strings.Contains(out, "cutover done") {
		t.Errorf("confirm output = %q, want it without a control sequence", out)
	}
}
