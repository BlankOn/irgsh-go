package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildScript_ArchOnly(t *testing.T) {
	for env, want := range map[string]string{"": "--build foo.dsc", "1": "--build --binary-arch foo.dsc"} {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "foo.dsc"), nil, 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "pbuilder"), []byte("#!/bin/sh\necho \"$@\" > calls\n"), 0755))
		script := strings.NewReplacer("/tmp/build/*.dsc", "*.dsc", "/var/cache/pbuilder/result", dir, "/tmp/build/", dir).Replace(pbockerBuildScript)
		cmd := exec.Command("bash", "-c", script)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "ARCH_ONLY="+env)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		calls, err := os.ReadFile(filepath.Join(dir, "calls"))
		require.NoError(t, err)
		assert.Equal(t, want, strings.TrimSpace(string(calls)))
	}
}

func TestRemoveSharedPackages(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"foo_1_arm64.deb", "foo-data_1_all.deb", "foo_1.dsc"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0644))
	}
	require.NoError(t, removeSharedPackages(dir))
	assert.NoFileExists(t, filepath.Join(dir, "foo-data_1_all.deb"))
	assert.FileExists(t, filepath.Join(dir, "foo_1_arm64.deb"))
	assert.FileExists(t, filepath.Join(dir, "foo_1.dsc"))
}
