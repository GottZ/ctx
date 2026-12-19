package config

import "testing"

// TestRerankConfidentThresholdKey: the label threshold of a cross-encoder
// answer is a hot, tenant-overridable key in the rerank group, it reaches the
// synthesis settings, and V79 keeps it in [0,1] (a cross-encoder relevance is
// a probability; above 1 no answer is ever confident, a negative value acts
// like 0). 0 is allowed: every cross-encoder answer confident, the label
// before the key.
func TestRerankConfidentThresholdKey(t *testing.T) {
	k1Entry(t, "rerank.confident_threshold", "CTX_RERANK_CONFIDENT_THRESHOLD", "0.06")

	c := validCfg(t, map[string]string{"rerank.confident_threshold": "0.2"})
	if got := c.SynthesisSettings().RerankConfidentThreshold; got != 0.2 {
		t.Errorf("SynthesisSettings().RerankConfidentThreshold = %v, want 0.2", got)
	}
	if got := Defaults().SynthesisSettings().RerankConfidentThreshold; got != 0.06 {
		t.Errorf("default RerankConfidentThreshold = %v, want 0.06", got)
	}

	for _, tc := range []struct {
		val  string
		want Severity
	}{
		{"-0.01", SeverityError},
		{"0", -1},
		{"0.06", -1},
		{"1", -1},
		{"1.01", SeverityError},
		{"NaN", SeverityError},
	} {
		c, _ := cfgFrom(t, map[string]string{"rerank.confident_threshold": tc.val})
		issues := Validate(c)
		if got := severityFor(issues, "rerank.confident_threshold"); got != tc.want {
			t.Errorf("rerank.confident_threshold=%s: severity %d, want %d (%v)", tc.val, got, tc.want, issues)
		}
	}
}
