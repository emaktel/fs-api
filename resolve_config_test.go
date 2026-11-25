package main

import "testing"

func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestResolveURLFromPostgrest(t *testing.T) {
	cases := map[string]string{
		"":                              "",
		"   ":                           "",
		"https://db.example.com/api":    "https://db.example.com/api/rpc/resolve_extension_user",
		"https://db.example.com/api/":   "https://db.example.com/api/rpc/resolve_extension_user",
		" https://db.example.com/api ":  "https://db.example.com/api/rpc/resolve_extension_user",
		"https://db.example.com/api///": "https://db.example.com/api/rpc/resolve_extension_user",
	}
	for in, want := range cases {
		if got := resolveURLFromPostgrest(in); got != want {
			t.Errorf("resolveURLFromPostgrest(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolveConfigPrecedence(t *testing.T) {
	tests := []struct {
		name       string
		env        map[string]string
		wantURL    string
		wantSecret string
	}{
		{
			name:       "nothing set: resolve is off, as before",
			env:        map[string]string{},
			wantURL:    "",
			wantSecret: "",
		},
		{
			name: "only the shared PostgREST values",
			env: map[string]string{
				"POSTGREST_RO_DB_URL": "https://ro.example.com/api",
				"POSTGREST_KEY":       "shared-key",
			},
			wantURL:    "https://ro.example.com/api/rpc/resolve_extension_user",
			wantSecret: "shared-key",
		},
		{
			name: "the older RESOLVE_* settings win over the shared ones",
			env: map[string]string{
				"RESOLVE_URL":         "https://old.example.com/rpc/resolve_extension_user",
				"RESOLVE_SECRET":      "old-key",
				"POSTGREST_RO_DB_URL": "https://ro.example.com/api",
				"POSTGREST_KEY":       "shared-key",
			},
			wantURL:    "https://old.example.com/rpc/resolve_extension_user",
			wantSecret: "old-key",
		},
		{
			name: "each setting falls back independently",
			env: map[string]string{
				"RESOLVE_SECRET":      "old-key",
				"POSTGREST_RO_DB_URL": "https://ro.example.com/api",
				"POSTGREST_KEY":       "shared-key",
			},
			wantURL:    "https://ro.example.com/api/rpc/resolve_extension_user",
			wantSecret: "old-key",
		},
		{
			name:       "a key without a URL leaves resolve off (the URL gates it)",
			env:        map[string]string{"POSTGREST_KEY": "shared-key"},
			wantURL:    "",
			wantSecret: "shared-key",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotURL, gotSecret := resolveConfig(envOf(tt.env))
			if gotURL != tt.wantURL || gotSecret != tt.wantSecret {
				t.Errorf("resolveConfig = (%q, %q), want (%q, %q)", gotURL, gotSecret, tt.wantURL, tt.wantSecret)
			}
		})
	}
}
