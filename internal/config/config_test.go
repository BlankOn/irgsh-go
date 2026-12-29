package config

import "testing"

func TestBuildQueue(t *testing.T) {
	for arch, want := range map[string]string{
		"":      "irgsh-verbeek",
		"amd64": "irgsh-verbeek",
		"arm64": "irgsh-verbeek-arm64",
	} {
		if got := BuildQueue("verbeek", arch); got != want {
			t.Errorf("BuildQueue(verbeek, %q) = %q, want %q", arch, got, want)
		}
	}
}
