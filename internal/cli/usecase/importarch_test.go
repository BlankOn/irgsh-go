package usecase_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/blankon/irgsh-go/internal/cli/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type realShell struct{}

func (realShell) Output(cmd string) (string, error) {
	out, err := exec.Command("bash", "-o", "pipefail", "-c", cmd).CombinedOutput()
	return string(out), err
}

func (realShell) Run(cmd string) error {
	return exec.Command("bash", "-o", "pipefail", "-c", cmd).Run()
}

func (s realShell) RunInteractive(cmd string) error { return s.Run(cmd) }

func writePackages(t *testing.T, root, suite, arch, packages string) {
	t.Helper()
	dir := filepath.Join(root, "dists", suite, "main", "binary-"+arch)
	require.NoError(t, os.MkdirAll(dir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Packages"), []byte(packages), 0644))
}

func writeRelease(t *testing.T, root, suite, sources string) {
	t.Helper()
	base := filepath.Join(root, "dists", suite)
	require.NoError(t, os.MkdirAll(filepath.Join(base, "main", "source"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(base, "main", "source", "Sources"), []byte(sources), 0644))
	release, err := exec.Command("bash", "-c", fmt.Sprintf(
		"cd '%s' && apt-ftparchive -o APT::FTPArchive::Release::Codename=%s -o APT::FTPArchive::Release::Suite=%s "+
			"-o APT::FTPArchive::Release::Components=main -o APT::FTPArchive::Release::Architectures='amd64 arm64' release .",
		base, suite, suite)).Output()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(base, "Release"), release, 0644))
}

func packageStanza(name, arch, version, extra string) string {
	return fmt.Sprintf("Package: %s\nVersion: %s\nArchitecture: %s\nMaintainer: T <t@example.org>\n"+
		"Filename: pool/%s_%s_%s.deb\nSize: 1\nSHA256: %064d\nDescription: test\n%s\n", name, version, arch, name, version, arch, 0, extra)
}

func sourceStanza(name, version string) string {
	return fmt.Sprintf("Package: %s\nBinary: %s\nVersion: %s\nArchitecture: any\nFormat: 3.0 (native)\nDirectory: pool\n"+
		"Files:\n %032d 1 %s_%s.dsc\nChecksums-Sha256:\n %064d 1 %s_%s.dsc\n\n", name, name, version, 0, name, version, 0, name, version)
}

func TestSubmitImport_ChecksEveryArchitecture(t *testing.T) {
	for _, tool := range []string{"apt-get", "apt-cache", "apt-ftparchive"} {
		if _, err := exec.LookPath(tool); err != nil {
			if os.Getenv("CI") != "" {
				t.Fatalf("%s is required in CI", tool)
			}
			t.Skipf("%s is not installed", tool)
		}
	}
	const both = "amd64 arm64"
	const needsLib = "Depends: lib (>= 2)\n"
	ok := func(arch string) string { return packageStanza("foo", arch, "2", "") }

	for name, tc := range map[string]struct {
		advertised   string
		amd64, arm64 string
		output       string
		fails        bool
	}{
		"both installable":      {both, ok("amd64"), ok("arm64"), "Dependency check passed for arm64.", false},
		"arm64 not installable": {both, ok("amd64"), packageStanza("foo", "arm64", "2", needsLib), "not installable on arm64, so it will keep", false},
		"arm64 not built yet":   {both, ok("amd64"), packageStanza("foo", "arm64", "1", ""), "Not available for arm64", false},
		"arm64 not published":   {both, ok("amd64"), "", "Not available for arm64", false},
		"arm64 needs more":      {both, ok("amd64"), packageStanza("foo", "arm64", "2", "Depends: extra\n") + packageStanza("extra", "arm64", "1", ""), "arm64 also needs these source packages, which this import does not include: extra", false},
		"amd64 not installable": {both, packageStanza("foo", "amd64", "2", needsLib), ok("arm64"), "", true},
		"older chief":           {"", ok("amd64"), "", "Dependency check passed.", false},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writePackages(t, root, "sid", "amd64", tc.amd64)
			writePackages(t, root, "sid", "arm64", tc.arm64)
			writeRelease(t, root, "sid", sourceStanza("foo", "2")+sourceStanza("extra", "1"))
			for _, arch := range []string{"amd64", "arm64"} {
				writePackages(t, root, "verbeek", arch, packageStanza("lib", arch, "1", ""))
			}
			writeRelease(t, root, "verbeek", "")

			chief := &mockChiefAPI{
				importResp: domain.SubmitResponse{PipelineID: "id"},
				repoInfo: domain.RepoInfo{PublicURL: "file://" + root, DistCodename: "verbeek", DistComponents: "main",
					DistArchitectures: tc.advertised},
			}
			var err error
			output := captureStdout(t, func() {
				_, err = newImportUsecaseWithShell(t, chief, &mockPipelineStore{}, realShell{}).
					SubmitImport(context.Background(), domain.ImportParams{
						SourceURL: "[trusted=yes] file://" + root, SourceDist: "sid", Dist: "verbeek", PackageNames: []string{"foo"},
					})
			})

			if tc.fails {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "lib (>= 2)")
				assert.Empty(t, chief.importSubmitted.PackageNames)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, []string{"foo"}, chief.importSubmitted.PackageNames)
			assert.Contains(t, output, tc.output)
			assert.Contains(t, output, "Dependency check passed.", "the amd64 check has to run")
		})
	}
}

func captureStdout(t *testing.T, run func()) string {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "stdout")
	require.NoError(t, err)
	previous := os.Stdout
	os.Stdout = file
	defer func() { os.Stdout = previous }()
	run()
	content, err := os.ReadFile(file.Name())
	require.NoError(t, err)
	return string(content)
}
