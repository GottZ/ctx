package backends

// Window discovery takes a one-model list for the row (#732 points 3 and 7):
// the rule of the vision probe's model-list source (#726). A server that
// lists one model runs that one; if it checked the name it would refuse
// every request of the row, so its window is the window the row's requests
// get or no window at all. metadata.model_list "exact" turns the rule off
// for a row whose server lists only the model it has loaded and swaps
// models by the request's name.

import (
	"context"
	"testing"
)

// TestDiscoverWindowTakesTheOnlyListedModel: the captured list of the live
// engine names its one model as Qwen/Qwen4-35B-A3B; the row sends
// Qwen4-35B-A3B-Spark (2026-12-18 17:15Z: not_listed before #732).
func TestDiscoverWindowTakesTheOnlyListedModel(t *testing.T) {
	captured := modelListWithCapabilities(t)
	for _, c := range []struct {
		name   string
		list   string
		model  string
		exact  bool
		routes map[string]string
		want   WindowDiscovery
	}{
		{"the live engine's list under another id", captured, "Qwen4-35B-A3B-Spark", false, nil,
			WindowDiscovery{Tokens: 1048576, Source: WindowSourceModelListOnly}},
		{"the listed id is still the exact source", captured, "Qwen/Qwen4-35B-A3B", false, nil,
			WindowDiscovery{Tokens: 1048576, Source: WindowSourceModelList}},
		{"sglang's one model under another id", sglangModels, "qwen4", false, nil,
			WindowDiscovery{Tokens: 393216, Source: WindowSourceModelListOnly}},
		{"the row opts out", captured, "Qwen4-35B-A3B-Spark", true, nil,
			WindowDiscovery{Reason: "not_listed"}},
		{"the row opts out, its own id still counts", captured, "Qwen/Qwen4-35B-A3B", true, nil,
			WindowDiscovery{Tokens: 1048576, Source: WindowSourceModelList}},
		{"two models, none the row's", llamaRouterModels, "Qwen4-35B-A3B-Spark", false, nil,
			WindowDiscovery{Reason: "not_listed"}},
		// Several entries that each name a window: the list cannot say which
		// model answers the row's name, so none of their windows is the row's.
		{"two models with windows, none the row's",
			`{"object":"list","data":[{"id":"model-a","max_model_len":131072},{"id":"model-b","max_model_len":32768}]}`,
			"Qwen4-35B-A3B-Spark", false, nil, WindowDiscovery{Reason: "not_listed"}},
		// The one entry names no window: the list says nothing for the row,
		// and /props keeps its own evidence (#704: a /props that names
		// another model is that model's window).
		{"the one entry without a window", `{"data":[{"id":"harrier-oss-v1-0.6b"}]}`, "Qwen4-35B-A3B-Spark", false,
			map[string]string{"GET /props?model=Qwen4-35B-A3B-Spark": `{"default_generation_settings":{"n_ctx":24576},"total_slots":1,"model_alias":"harrier-oss-v1-0.6b"}`},
			WindowDiscovery{Reason: "not_listed"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			routes := map[string]string{"GET /v1/models": c.list}
			for k, v := range c.routes {
				routes[k] = v
			}
			s := newWindowStandIn(t, routes)
			b := &Backend{Host: s.srv.URL, Protocol: ProtocolOpenAI, ProviderClass: ProviderGeneric}
			if c.exact {
				b.Metadata = map[string]any{"model_list": ModelListExact}
			}
			if got := DiscoverWindow(context.Background(), b, c.model); got != c.want {
				t.Errorf("DiscoverWindow = %+v, want %+v (requests %v)", got, c.want, s.requests())
			}
		})
	}
}

// TestCapabilityProbeModelListExactOptOut: the vision probe's one-entry
// rule reads the same opt-out.
func TestCapabilityProbeModelListExactOptOut(t *testing.T) {
	for _, tc := range []struct {
		name, model  string
		exact        bool
		want, reason string
	}{
		{"one model under another id", "Qwen4-35B-A3B-Spark", false, "true", ""},
		{"opted out, another id", "Qwen4-35B-A3B-Spark", true, "unknown", "not_listed"},
		{"opted out, the listed id", "Qwen/Qwen4-35B-A3B", true, "true", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEngine(t, map[string]engineRoute{"/v1/models": {200, modelListWithCapabilities(t)}})
			row := capRow("engine", e.srv.URL, ProtocolOpenAI, ProviderGeneric, tc.model)
			if tc.exact {
				row.Metadata = map[string]any{"model_list": ModelListExact}
			}
			p := capPool(t, row)
			p.ProbeCapabilities(context.Background())
			c := p.Capabilities("engine")
			if got := visionOf(c); got != tc.want || c.Reason != tc.reason {
				t.Fatalf("vision=%s reason=%q, want vision=%s reason=%q", got, c.Reason, tc.want, tc.reason)
			}
		})
	}
}

// TestCapabilityFingerprintCarriesTheModelListRule: setting or clearing the
// opt-out moves the fingerprint, so a reload drops an answer learned under
// the other rule instead of keeping it until the next cadence round.
func TestCapabilityFingerprintCarriesTheModelListRule(t *testing.T) {
	plain := capRow("r", "http://gpu:8000", ProtocolOpenAI, ProviderGeneric, "m")
	exact := plain
	exact.Metadata = map[string]any{"model_list": ModelListExact}
	other := plain
	other.Metadata = map[string]any{"note": "x"}
	if capFingerprint(&plain) == capFingerprint(&exact) {
		t.Fatal("the opt-out does not move the fingerprint")
	}
	if capFingerprint(&plain) != capFingerprint(&other) {
		t.Fatal("an unrelated metadata key moved the fingerprint")
	}
}

// TestValidateModelList: metadata.model_list must name a known rule (a typo
// would leave the one-entry rule on silently); any scope may carry it.
func TestValidateModelList(t *testing.T) {
	for _, scope := range []string{GlobalScope, "acme"} {
		b := validBackend()
		b.Scope = scope
		b.Host = "https://gpu.example.com"
		b.Metadata = map[string]any{"model_list": "exact"}
		if _, errs := ValidateBackend(&b); fieldHit(errs, "metadata.model_list") {
			t.Errorf("scope %s: model_list=exact rejected: %+v", scope, errs)
		}
		if !b.ExactModelList() {
			t.Errorf("scope %s: ExactModelList() = false", scope)
		}
	}
	for _, bad := range []any{"loaded_only", "", true, 1, nil} {
		b := validBackend()
		b.Metadata = map[string]any{"model_list": bad}
		_, errs := ValidateBackend(&b)
		if !fieldHit(errs, "metadata.model_list") {
			t.Errorf("model_list=%#v passed, want a FieldError", bad)
		}
		for _, e := range errs {
			if e.Field == "metadata.model_list" && e.Message != "must be one of: exact" {
				t.Errorf("model_list=%#v refused with %q, want the known rules named", bad, e.Message)
			}
		}
		if b.ExactModelList() {
			t.Errorf("model_list=%#v resolves to exact", bad)
		}
	}
}
