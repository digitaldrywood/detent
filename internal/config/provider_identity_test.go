package config

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestProviderIdentityAntigravity(t *testing.T) {
	t.Parallel()

	decodeOptions := func(t *testing.T, raw string) BackendOptions {
		t.Helper()
		var opts BackendOptions
		if err := yaml.Unmarshal([]byte(raw), &opts); err != nil {
			t.Fatalf("yaml.Unmarshal(%q): %v", raw, err)
		}
		return opts
	}

	base := AgentBackend{
		ID:       "antigravity",
		Kind:     AgentBackendAntigravity,
		Protocol: "stream-json",
		Command:  "agy",
		Provider: "google",
		Options:  decodeOptions(t, "home: /var/tmp/detent-agy-home\neffort: medium\n"),
	}
	baseID := ProviderIdentity(base)

	for _, test := range []struct {
		name    string
		backend AgentBackend
		same    bool
	}{
		{
			name: "default protocol and command normalize to stream-json and agy",
			backend: AgentBackend{
				ID:       "antigravity-other",
				Kind:     AgentBackendAntigravity,
				Provider: " google ",
				Options:  decodeOptions(t, "home: /var/tmp/detent-agy-home/\neffort: high\nturn_timeout_ms: 90000\nstall_timeout_ms: 30000\n"),
			},
			same: true,
		},
		{
			name: "effort and timeouts excluded from identity",
			backend: AgentBackend{
				ID:       "antigravity",
				Kind:     AgentBackendAntigravity,
				Protocol: "STREAM-JSON",
				Command:  " agy ",
				Provider: "google",
				Options:  decodeOptions(t, "home: /var/tmp/detent-agy-home\neffort: low\nturn_timeout_ms: 5000\n"),
			},
			same: true,
		},
		{
			name: "different provider produces distinct identity",
			backend: AgentBackend{
				ID:       "antigravity",
				Kind:     AgentBackendAntigravity,
				Protocol: "stream-json",
				Command:  "agy",
				Options:  decodeOptions(t, "home: /var/tmp/detent-agy-home\n"),
			},
			same: false,
		},
		{
			name: "different home produces distinct identity",
			backend: AgentBackend{
				ID:       "antigravity",
				Kind:     AgentBackendAntigravity,
				Protocol: "stream-json",
				Command:  "agy",
				Provider: "google",
				Options:  decodeOptions(t, "home: /var/tmp/other-agy-home\n"),
			},
			same: false,
		},
		{
			name: "default home vs explicit home produces distinct identity",
			backend: AgentBackend{
				ID:       "antigravity",
				Kind:     AgentBackendAntigravity,
				Protocol: "stream-json",
				Command:  "agy",
				Provider: "google",
			},
			same: false,
		},
		{
			name: "different shell produces distinct identity",
			backend: AgentBackend{
				ID:       "antigravity",
				Kind:     AgentBackendAntigravity,
				Protocol: "stream-json",
				Command:  "agy",
				Provider: "google",
				Options:  decodeOptions(t, "home: /var/tmp/detent-agy-home\nshell: /bin/zsh\n"),
			},
			same: false,
		},
		{
			name: "different command produces distinct identity",
			backend: AgentBackend{
				ID:       "antigravity",
				Kind:     AgentBackendAntigravity,
				Protocol: "stream-json",
				Command:  "/opt/bin/agy",
				Provider: "google",
				Options:  decodeOptions(t, "home: /var/tmp/detent-agy-home\n"),
			},
			same: false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := ProviderIdentity(test.backend)
			if (got == baseID) != test.same {
				t.Fatalf("ProviderIdentity(%s) equal=%t, want %t", test.name, got == baseID, test.same)
			}
		})
	}
}
