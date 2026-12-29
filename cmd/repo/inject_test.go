package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/blankon/irgsh-go/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testArchive struct {
	t    *testing.T
	root string
}

type testDeb struct{ name, arch, content string }

func newTestArchive(t *testing.T, extraTools ...string) *testArchive {
	t.Helper()
	for _, tool := range append([]string{"reprepro", "dpkg-deb", "dpkg-source"}, extraTools...) {
		if _, err := exec.LookPath(tool); err != nil {
			if os.Getenv("CI") != "" {
				t.Fatalf("%s is required in CI", tool)
			}
			t.Skipf("%s is not installed", tool)
		}
	}
	a := &testArchive{t: t, root: t.TempDir()}
	a.write("repo/conf/distributions",
		"Codename: verbeek\nSuite: verbeek\nComponents: main extras\nArchitectures: amd64 arm64 i386 source\n")
	return a
}

func (a *testArchive) write(path, content string) {
	a.t.Helper()
	path = filepath.Join(a.root, path)
	require.NoError(a.t, os.MkdirAll(filepath.Dir(path), 0755))
	require.NoError(a.t, os.WriteFile(path, []byte(content), 0644))
}

func (a *testArchive) command(dir, name string, args ...string) string {
	a.t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = filepath.Join(a.root, dir)
	out, err := cmd.CombinedOutput()
	require.NoError(a.t, err, "%s %v: %s", name, args, out)
	return string(out)
}

func (a *testArchive) source(version, content string) string {
	a.t.Helper()
	dir := "src-" + version + "-" + content
	tree := dir + "/foo-" + version
	a.write(tree+"/content", content)
	a.write(tree+"/debian/source/format", "3.0 (native)\n")
	a.write(tree+"/debian/changelog", fmt.Sprintf(
		"foo (%s) verbeek; urgency=low\n\n  * Test.\n\n -- T <t@example.org>  Tue, 29 Dec 2026 00:00:00 +0000\n", version))
	a.write(tree+"/debian/control", "Source: foo\nSection: misc\nPriority: optional\nMaintainer: T <t@example.org>\n\n"+
		"Package: foo\nArchitecture: any\nDescription: test\n")
	a.command(dir, "dpkg-source", "-b", "foo-"+version)
	return dir
}

func (a *testArchive) artifact(name, sourceDir, version string, debs ...testDeb) string {
	a.t.Helper()
	for _, pattern := range []string{"*.dsc", "*.tar.*"} {
		files, err := filepath.Glob(filepath.Join(a.root, sourceDir, pattern))
		require.NoError(a.t, err)
		for _, file := range files {
			content, err := os.ReadFile(file)
			require.NoError(a.t, err)
			a.write(name+"/"+filepath.Base(file), string(content))
		}
	}
	for _, deb := range debs {
		tree := name + "-trees/" + deb.name + "-" + deb.arch
		a.write(tree+"/usr/share/"+deb.name+"/content", deb.content)
		a.write(tree+"/DEBIAN/control", fmt.Sprintf(
			"Package: %s\nSource: foo\nVersion: %s\nArchitecture: %s\nMaintainer: T <t@example.org>\n"+
				"Section: misc\nPriority: optional\nDescription: test\nX-Content: %s\n",
			deb.name, version, deb.arch, deb.content))
		a.command("", "dpkg-deb", "--root-owner-group", "-b", tree,
			fmt.Sprintf("%s/%s_%s_%s.deb", name, deb.name, version, deb.arch))
	}
	return name
}

func (a *testArchive) publish(artifact, arch string, replace bool) error {
	a.t.Helper()
	step, err := packageInjection{
		logPath:     filepath.Join(a.root, artifact+".log"),
		artifactDir: filepath.Join(a.root, artifact),
		distDir:     filepath.Join(a.root, "repo"),
		dist:        "verbeek",
		component:   "main",
		arch:        arch,
		replace:     replace,
	}.inject()
	if err != nil {
		return fmt.Errorf("%s: %w", step, err)
	}
	return nil
}

func (a *testArchive) contents() []string {
	a.t.Helper()
	out := a.command("repo", "reprepro", "--list-format",
		"${$architecture} ${package} ${version} ${X-Content}\n", "list", "verbeek")
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		lines = append(lines, strings.TrimSpace(line))
	}
	sort.Strings(lines)
	return lines
}

func TestInject_ArchitecturesPublishIndependentlyInEitherOrder(t *testing.T) {
	for _, order := range [][]string{{"amd64", "arm64"}, {"arm64", "amd64"}} {
		for _, replace := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s first, replace=%v", order[0], replace), func(t *testing.T) {
				a := newTestArchive(t)
				src := a.source("1", "s")
				a.artifact("amd64", src, "1", testDeb{"foo", "amd64", "x"}, testDeb{"foo-data", "all", "x"})
				a.artifact("arm64", src, "1", testDeb{"foo", "arm64", "y"})

				for _, arch := range order {
					require.NoError(t, a.publish(arch, arch, replace))
				}

				assert.Equal(t, []string{
					"amd64 foo 1 x", "amd64 foo-data 1 x",
					"arm64 foo 1 y", "arm64 foo-data 1 x",
					"i386 foo-data 1 x", "source foo 1",
				}, a.contents())
			})
		}
	}
}

func TestInject_ReplaceKeepsTheOtherArchitecture(t *testing.T) {
	a := newTestArchive(t)
	src := a.source("1", "s")
	a.artifact("amd64", src, "1", testDeb{"foo", "amd64", "x"}, testDeb{"foo-data", "all", "x"})
	a.artifact("arm64", src, "1", testDeb{"foo", "arm64", "y"}, testDeb{"foo-gone", "arm64", "y"})
	require.NoError(t, a.publish("amd64", "amd64", false))
	require.NoError(t, a.publish("arm64", "arm64", false))

	a.artifact("arm64-rebuild", src, "1", testDeb{"foo", "arm64", "rebuilt"})
	require.Error(t, a.publish("arm64-rebuild", "arm64", false), "a changed rebuild needs replace")
	require.NoError(t, a.publish("arm64-rebuild", "arm64", true))
	assert.Equal(t, []string{
		"amd64 foo 1 x", "amd64 foo-data 1 x",
		"arm64 foo 1 rebuilt", "arm64 foo-data 1 x",
		"i386 foo-data 1 x", "source foo 1",
	}, a.contents())

	resigned := a.source("1", "resigned")
	a.artifact("amd64-rebuild", resigned, "1", testDeb{"foo", "amd64", "new"}, testDeb{"foo-data", "all", "new"})
	require.NoError(t, a.publish("amd64-rebuild", "amd64", true))
	assert.Equal(t, []string{
		"amd64 foo 1 new", "amd64 foo-data 1 new",
		"arm64 foo 1 rebuilt", "arm64 foo-data 1 new",
		"i386 foo-data 1 new", "source foo 1",
	}, a.contents())
}

func TestInject_ReplaceAllowsAnOlderVersion(t *testing.T) {
	a := newTestArchive(t)
	a.artifact("v2", a.source("2", "s"), "2", testDeb{"foo", "amd64", "x"})
	a.artifact("v1", a.source("1", "s"), "1", testDeb{"foo", "amd64", "x"})
	require.NoError(t, a.publish("v2", "amd64", true))

	require.Error(t, a.publish("v1", "amd64", false))
	assert.Equal(t, []string{"amd64 foo 2 x", "source foo 2"}, a.contents())

	require.NoError(t, a.publish("v1", "amd64", true))
	assert.Equal(t, []string{"amd64 foo 1 x", "source foo 1"}, a.contents())
}

func TestInject_RejectsWithoutChangingTheArchive(t *testing.T) {
	a := newTestArchive(t)
	src := a.source("1", "s")
	a.artifact("amd64", src, "1", testDeb{"foo", "amd64", "x"})
	require.NoError(t, a.publish("amd64", "amd64", false))
	before := a.contents()

	a.artifact("other-source", a.source("1", "different"), "1", testDeb{"foo", "arm64", "y"})
	assert.Error(t, a.publish("other-source", "arm64", false), "same version from a different source")
	assert.Equal(t, before, a.contents())

	a.artifact("wrong-arch", src, "1", testDeb{"foo", "amd64", "z"})
	assert.ErrorContains(t, a.publish("wrong-arch", "arm64", true), `this job publishes "arm64"`)
	assert.Equal(t, before, a.contents())

	a.artifact("no-debs", src, "1")
	assert.ErrorContains(t, a.publish("no-debs", "arm64", true), "no .deb files")
	assert.Equal(t, before, a.contents())

	a.artifact("stale", a.source("0", "s"), "0", testDeb{"foo", "arm64", "y"})
	assert.Error(t, a.publish("stale", "arm64", false), "a newer source is already published")
	assert.Equal(t, before, a.contents())
}

func TestJobArch(t *testing.T) {
	assert.Equal(t, "amd64", jobArch(map[string]interface{}{}))
	assert.Equal(t, "arm64", jobArch(map[string]interface{}{"arch": "arm64"}))
}

func TestRepo_PublishesTheJobArchitecture(t *testing.T) {
	a := newTestArchive(t, "wget")
	require.NoError(t, os.Rename(filepath.Join(a.root, "repo"), filepath.Join(a.root, "verbeek")))
	src := a.source("1", "s")
	a.artifact("job-amd64", src, "1", testDeb{"foo", "amd64", "x"})
	a.artifact("job-arm64", src, "1", testDeb{"foo", "arm64", "y"})
	a.write("served/artifacts/.keep", "")
	a.command("", "tar", "-zcf", "served/artifacts/job-amd64.tar.gz", "job-amd64")
	a.command("", "tar", "-zcf", "served/artifacts/job-arm64.tar.gz", "job-arm64")
	chief := httptest.NewServer(http.FileServer(http.Dir(filepath.Join(a.root, "served"))))
	defer chief.Close()

	previous := irgshConfig
	defer func() { irgshConfig = previous }()
	irgshConfig = config.IrgshConfig{IsDev: true}
	irgshConfig.Chief.Address = chief.URL
	irgshConfig.Repo.Workdir = a.root
	irgshConfig.Repo.DistCodename = "verbeek"

	payload := `{"taskUUID":"job-%s","dist":"verbeek","packageName":"foo","packageVersion":"1","maintainer":"T",` +
		`"component":"main","isExperimental":false,"forceVersion":true%s}`
	require.NoError(t, Repo(fmt.Sprintf(payload, "amd64", "")))
	require.NoError(t, Repo(fmt.Sprintf(payload, "arm64", `,"arch":"arm64"`)))
	assert.Error(t, Repo(fmt.Sprintf(payload, "arm64", "")), "a payload without an architecture means amd64")

	out := a.command("verbeek", "reprepro", "list", "verbeek")
	assert.Equal(t, "verbeek|main|amd64: foo 1\nverbeek|main|arm64: foo 1\nverbeek|main|source: foo 1\n", out)
}
