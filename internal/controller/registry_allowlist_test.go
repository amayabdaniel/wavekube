package controller

import "testing"

// docs/SECURITY_REVIEW_2026-09.md 5 called the allowed-registry check
// "prefix-match". The two call sites spelled that prefix differently -- the
// GNodeB controller did `image[:len(reg)] == reg`, the security controller did
// `strings.HasPrefix` -- and neither respected the structure of an image
// reference, so a registry the operator never allowed could satisfy the check
// by sharing a prefix with one they did.
func TestImageFromAllowedRegistry(t *testing.T) {
	cases := []struct {
		name       string
		image      string
		registries []string
		want       bool
		why        string
	}{
		{
			name:       "exact registry and repo",
			image:      "nvcr.io/nvidia/aerial/aerial-ran:24.3",
			registries: []string{"nvcr.io/nvidia"},
			want:       true,
		},
		{
			name:       "policy written with a trailing slash",
			image:      "nvcr.io/nvidia/aerial:24.3",
			registries: []string{"nvcr.io/nvidia/"},
			want:       true,
			why:        "both spellings of the same intention must behave the same",
		},
		{
			name:       "registry host only",
			image:      "nvcr.io/anything:1",
			registries: []string{"nvcr.io"},
			want:       true,
		},
		{
			name:       "one of several",
			image:      "ghcr.io/amayabdaniel/wavekube:v1",
			registries: []string{"nvcr.io/nvidia", "ghcr.io/amayabdaniel"},
			want:       true,
		},

		// The flaw. Each of these passed the old prefix test.
		{
			name:       "lookalike host suffixed onto the allowed one",
			image:      "nvcr.io.attacker.example/aerial:latest",
			registries: []string{"nvcr.io"},
			want:       false,
			why:        "nvcr.io.attacker.example is a domain anyone can register; it is not nvcr.io",
		},
		{
			name:       "lookalike org suffixed onto the allowed one",
			image:      "nvcr.io/nvidia-evil/payload:latest",
			registries: []string{"nvcr.io/nvidia"},
			want:       false,
			why:        "a trailing slash in the policy closed this by accident; without one it was open",
		},
		{
			name:       "allowed value as a mid-path component",
			image:      "evil.example/nvcr.io/nvidia/aerial:1",
			registries: []string{"nvcr.io/nvidia"},
			want:       false,
			why:        "the allowed registry must be the start of the reference, not somewhere in it",
		},

		// Degenerate inputs that must not be read as permission.
		{
			name:       "image equal to the allowed registry",
			image:      "nvcr.io/nvidia",
			registries: []string{"nvcr.io/nvidia"},
			want:       false,
			why:        "a bare registry path with no image after it is not an image reference",
		},
		{
			name:       "nothing after the slash",
			image:      "nvcr.io/nvidia/",
			registries: []string{"nvcr.io/nvidia"},
			want:       false,
		},
		{
			name:       "empty image",
			image:      "",
			registries: []string{"nvcr.io"},
			want:       false,
		},
		{
			name:       "empty allowlist entry must not allow everything",
			image:      "evil.example/x:1",
			registries: []string{""},
			want:       false,
			why:        "an empty string is a prefix of every image; a blank policy line must not be a wildcard",
		},
		{
			name:       "whitespace-only allowlist entry",
			image:      "evil.example/x:1",
			registries: []string{"   "},
			want:       false,
		},
		{
			name:       "no registries at all",
			image:      "evil.example/x:1",
			registries: nil,
			want:       false,
			why:        "callers gate on len(AllowedRegistries) > 0; the helper itself must not default to allow",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := imageFromAllowedRegistry(c.image, c.registries)
			if got != c.want {
				t.Errorf("imageFromAllowedRegistry(%q, %v) = %v, want %v\n%s",
					c.image, c.registries, got, c.want, c.why)
			}
		})
	}
}

func TestPolicyViolationError_NamesItsRule(t *testing.T) {
	err := &PolicyViolationError{Rule: "AllowedRegistries", Message: "image \"x\" is not allowed"}
	msg := err.Error()
	for _, want := range []string{"AllowedRegistries", "image \"x\" is not allowed"} {
		if !contains(msg, want) {
			t.Errorf("error message %q does not contain %q", msg, want)
		}
	}
}
