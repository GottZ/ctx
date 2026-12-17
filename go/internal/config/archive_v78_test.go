package config

import "testing"

// TestValidateArchive is V78 (#677): archive.tenants takes tenant ids only
// (a slug would switch on the next tenant of that name), and
// archive.pipeline_share lies in [0, 1].
func TestValidateArchive(t *testing.T) {
	for _, c := range []struct {
		name    string
		tenants string
		share   float64
		fields  []string
	}{
		{"defaults", "", 0.6, nil},
		{"ids", "00000000-0000-0000-0000-0000000d3fa0, 019F0000-0000-7000-8000-0000000000A1", 1, nil},
		{"no share of its own", "", 0, nil},
		{"slug", "default", 0.6, []string{"archive.tenants"}},
		{"share above one", "", 1.5, []string{"archive.pipeline_share"}},
		{"negative share", "", -0.1, []string{"archive.pipeline_share"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := &Config{}
			cfg.Archive.Tenants, cfg.Archive.PipelineShare = c.tenants, c.share
			got := validateArchive(cfg)
			if len(got) != len(c.fields) {
				t.Fatalf("issues %v, want fields %v", got, c.fields)
			}
			for i, is := range got {
				if is.Field != c.fields[i] || is.Severity != SeverityError {
					t.Errorf("issue %v, want an error on %s", is, c.fields[i])
				}
			}
		})
	}
}
