package main

import "testing"

func TestCheckBuildTarget(t *testing.T) {
	tests := []struct {
		name       string
		raw        map[string]interface{}
		servedArch string
		wantErr    bool
	}{
		{"matching", map[string]interface{}{"dist": "verbeek", "arch": "arm64"}, "arm64", false},
		{"payload without arch on amd64", map[string]interface{}{"dist": "verbeek"}, "amd64", false},
		{"payload without arch on arm64", map[string]interface{}{"dist": "verbeek"}, "arm64", true},
		{"amd64 job on arm64", map[string]interface{}{"dist": "verbeek", "arch": "amd64"}, "arm64", true},
		{"arm64 job on amd64", map[string]interface{}{"dist": "verbeek", "arch": "arm64"}, "amd64", true},
		{"other dist", map[string]interface{}{"dist": "sinambung", "arch": "amd64"}, "amd64", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkBuildTarget(tt.raw, "verbeek", tt.servedArch)
			if (err != nil) != tt.wantErr {
				t.Fatalf("checkBuildTarget() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
