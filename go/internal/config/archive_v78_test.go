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

// TestValidateArchiveHeaders is V78 for archive.headers (#697): one of the
// three levels, trimmed and lowered in place; empty reads as all and is
// written back; anything else is fatal.
func TestValidateArchiveHeaders(t *testing.T) {
	for _, c := range []struct {
		in, want string
		bad      bool
	}{
		{"", "all", false},
		{"all", "all", false},
		{" No-Credentials ", "no-credentials", false},
		{"NONE", "none", false},
		{"redacted", "redacted", true},
		{"no_credentials", "no_credentials", true},
	} {
		cfg := &Config{}
		cfg.Archive.Headers, cfg.Archive.PipelineShare = c.in, 0.6
		got := validateArchive(cfg)
		if c.bad != (len(got) == 1 && got[0].Field == "archive.headers" && got[0].Severity == SeverityError) || (!c.bad && len(got) != 0) {
			t.Errorf("%q: issues %v, want bad=%v", c.in, got, c.bad)
		}
		if cfg.Archive.Headers != c.want {
			t.Errorf("%q: written back as %q, want %q", c.in, cfg.Archive.Headers, c.want)
		}
	}
}

// TestValidateArchiveColdDir: V78 takes one absolute path or none (#698).
func TestValidateArchiveColdDir(t *testing.T) {
	for dir, ok := range map[string]bool{"": true, "/archive": true, "/mnt/archive/ctx": true, "archive": false, "./archive": false, "/a,/b": false} {
		c := &Config{}
		c.Archive.ColdDir = dir
		issues := validateArchive(c)
		if ok != !HasErrors(issues) {
			t.Errorf("archive.cold_dir %q: %v", dir, issues)
		}
	}
}
