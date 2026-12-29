package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/blankon/irgsh-go/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type importFixture struct {
	*testArchive
	log string
}

func newImportFixture(t *testing.T, architectures string) *importFixture {
	t.Helper()
	f := &importFixture{testArchive: newTestArchive(t, "apt-get", "apt-cache", "apt-ftparchive", "curl")}
	conf := "Codename: %s\nSuite: %s\nComponents: main\nArchitectures: %s source\n"
	f.write("verbeek/conf/distributions", fmt.Sprintf(conf, "verbeek", "verbeek", architectures))
	f.write("verbeek/conf/options", "outdir +b/www\n")
	f.write("upstream/conf/distributions", fmt.Sprintf(conf, "sid", "unstable", "amd64 arm64 i386"))
	f.command("verbeek", "reprepro", "export")
	f.command("upstream", "reprepro", "export")

	chief := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if file, _, err := r.FormFile("uploadFile"); err == nil {
			content, _ := io.ReadAll(file)
			f.log = string(content)
		}
	}))
	previous := irgshConfig
	t.Cleanup(func() { irgshConfig = previous; chief.Close() })
	irgshConfig = config.IrgshConfig{IsDev: true}
	irgshConfig.Chief.Address = chief.URL
	irgshConfig.Repo.Workdir = f.root
	irgshConfig.Repo.DistCodename = "verbeek"
	irgshConfig.Repo.DistComponents = "main"
	irgshConfig.Repo.DistSupportedArchitectures = "amd64 arm64 source"
	return f
}

type importDeb struct{ name, arch, version, relations string }

func (f *importFixture) add(repo, dist, sourceVersion string, debs ...importDeb) {
	f.t.Helper()
	if sourceVersion != "" {
		var names []string
		for _, deb := range debs {
			names = append(names, deb.name)
		}
		dir := "src-" + sourceVersion + "-s"
		if _, err := os.Stat(filepath.Join(f.root, dir)); err != nil {
			f.source(sourceVersion, "s")
		}
		dsc := f.root + "/" + dir + "/foo_" + sourceVersion + ".dsc"
		content, err := os.ReadFile(dsc)
		require.NoError(f.t, err)
		named := dir + "/named-" + repo + "/foo_" + sourceVersion + ".dsc"
		f.write(named, strings.Replace(string(content), "Binary: foo\n", "Binary: "+strings.Join(uniqueLines(strings.Join(append(names, "foo", "foo-data"), "\n")), ", ")+"\n", 1))
		tarballs, err := filepath.Glob(filepath.Join(f.root, dir, "*.tar.*"))
		require.NoError(f.t, err)
		for _, tarball := range tarballs {
			content, err := os.ReadFile(tarball)
			require.NoError(f.t, err)
			f.write(dir+"/named-"+repo+"/"+filepath.Base(tarball), string(content))
		}
		f.command(repo, "reprepro", "-T", "dsc", "remove", dist, "foo")
		f.command(repo, "reprepro", "--section", "misc", "--priority", "optional", "includedsc", dist, filepath.Join(f.root, named))
	}
	for _, deb := range debs {
		tree := fmt.Sprintf("trees/%s/%s-%s-%s", repo, deb.name, deb.arch, deb.version)
		relations := deb.relations
		if !strings.Contains(relations, "Source:") && deb.name != "foo" {
			relations = "Source: foo\n" + relations
		}
		f.write(tree+"/DEBIAN/control", fmt.Sprintf(
			"Package: %s\nVersion: %s\nArchitecture: %s\nMaintainer: T <t@example.org>\nSection: misc\nPriority: optional\n%sDescription: test\n",
			deb.name, deb.version, deb.arch, relations))
		file := fmt.Sprintf("%s/%s.deb", f.root, tree)
		f.command("", "dpkg-deb", "--root-owner-group", "-b", tree, file)
		f.command(repo, "reprepro", "includedeb", dist, file)
	}
}

func (f *importFixture) run(change func(*importSubmission)) error {
	f.t.Helper()
	submission := importSubmission{
		TaskUUID: fmt.Sprintf("import-%d", len(f.log)), SourceURL: "file://" + f.root + "/upstream",
		Dist: "verbeek", SourceDist: "sid", SourceComponent: "main",
		PackageNames: []string{"foo"}, Component: "main", Insecure: true,
	}
	if change != nil {
		change(&submission)
	}
	payload, err := json.Marshal(submission)
	require.NoError(f.t, err)
	err = Import(string(payload))
	if err != nil {
		f.t.Logf("import failed: %v", err)
	}
	return err
}

func (f *importFixture) published() []string {
	f.t.Helper()
	lines := uniqueLines(f.command("verbeek", "reprepro", "--list-format", "${$architecture} ${package} ${version}\n", "list", "verbeek"))
	sort.Strings(lines)
	return lines
}

func TestImport_ReplacesEveryArchitecture(t *testing.T) {
	f := newImportFixture(t, "amd64 arm64 i386")
	f.add("verbeek", "verbeek", "1",
		importDeb{"foo", "amd64", "1", ""}, importDeb{"foo", "arm64", "1", ""}, importDeb{"foo", "i386", "1", ""},
		importDeb{"foo-data", "all", "1", ""}, importDeb{"foo-old", "amd64", "1", ""}, importDeb{"foo-old", "arm64", "1", ""})
	f.add("upstream", "sid", "2",
		importDeb{"foo", "amd64", "2", "Depends: foo-data (= 2)\n"}, importDeb{"foo", "arm64", "2+b1", "Source: foo (2)\nDepends: foo-data (= 2)\n"},
		importDeb{"foo", "i386", "2", "Depends: foo-data (= 2)\n"},
		importDeb{"foo-data", "all", "2", "Multi-Arch: foreign\n"}, importDeb{"foo-new", "arm64", "2", ""}, importDeb{"foo-new", "i386", "2", ""})

	require.NoError(t, f.run(func(s *importSubmission) { s.DryRun = true }))
	assert.Contains(t, f.published(), "arm64 foo 1", "a dry run changes nothing")

	require.NoError(t, f.run(nil), f.log)
	want := []string{
		"amd64 foo 2", "amd64 foo-data 2",
		"arm64 foo 2+b1", "arm64 foo-data 2", "arm64 foo-new 2",
		"i386 foo 2", "i386 foo-data 2",
		"source foo 2",
	}
	assert.Equal(t, want, f.published())
	assert.Contains(t, f.log, "foo-new is not available for amd64")

	require.NoError(t, f.run(nil), "importing the published version again is a no-op")
	assert.Equal(t, want, f.published())
	require.NoError(t, f.run(func(s *importSubmission) { s.ForceVersion = true }))
	assert.Equal(t, want, f.published())
}

func TestImport_KeepsAnArchitectureItCannotReplace(t *testing.T) {
	existing := []importDeb{{"foo", "amd64", "1", ""}, {"foo", "arm64", "1", ""}, {"foo-data", "all", "1", ""}}
	for name, tc := range map[string]struct {
		arm64 []importDeb
		log   string
	}{
		"not built yet": {[]importDeb{{"foo", "arm64", "1", ""}}, "foo 2 is not built for arm64 yet"},
		"not published": {nil, "foo is not available for arm64"},
		"uninstallable": {[]importDeb{{"foo", "arm64", "2", "Depends: missing\n"}}, "SKIPPED: arm64 keeps the packages it already has"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newImportFixture(t, "amd64 arm64")
			f.add("verbeek", "verbeek", "1", existing...)
			f.add("upstream", "sid", "2", append([]importDeb{{"foo", "amd64", "2", ""}, {"foo-data", "all", "2", ""}}, tc.arm64...)...)

			require.NoError(t, f.run(nil), f.log)

			assert.Equal(t, []string{
				"amd64 foo 2", "amd64 foo-data 2", "arm64 foo 1", "arm64 foo-data 2", "source foo 2",
			}, f.published())
			assert.Contains(t, f.log, tc.log)
		})
	}
}

func TestImport_FailsWithoutChangingTheArchive(t *testing.T) {
	for name, tc := range map[string]struct {
		upstream []importDeb
		log      string
	}{
		"amd64 is uninstallable":                 {[]importDeb{{"foo", "amd64", "2", "Depends: missing\n"}, {"foo", "arm64", "2", ""}}, "unmet dependencies"},
		"amd64 is not built yet":                 {[]importDeb{{"foo", "amd64", "1", ""}, {"foo", "arm64", "2", ""}}, "foo 2 is not built for amd64 yet"},
		"only arm64 exists and is uninstallable": {[]importDeb{{"foo", "arm64", "2", "Depends: missing\n"}}, "unmet dependencies"},
		"nothing is available":                   {nil, "none of the binary packages"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newImportFixture(t, "amd64 arm64")
			f.add("verbeek", "verbeek", "1", importDeb{"foo", "amd64", "1", ""}, importDeb{"foo", "arm64", "1", ""})
			f.add("upstream", "sid", "2", tc.upstream...)
			before := f.published()

			require.Error(t, f.run(nil))

			assert.Equal(t, before, f.published())
			assert.Contains(t, f.log, tc.log)
		})
	}
}

func TestImport_IgnoreDependenciesImportsEveryArchitecture(t *testing.T) {
	f := newImportFixture(t, "amd64 arm64")
	f.add("upstream", "sid", "2", importDeb{"foo", "amd64", "2", ""}, importDeb{"foo", "arm64", "2", "Depends: missing\n"})
	require.NoError(t, f.run(func(s *importSubmission) { s.IgnoreDependencies = true }))
	assert.Equal(t, []string{"amd64 foo 2", "arm64 foo 2", "source foo 2"}, f.published())
}

func TestImport_PartialArchitectureResolvesNextToThePrimary(t *testing.T) {
	f := newImportFixture(t, "amd64 i386")
	f.add("verbeek", "verbeek", "1", importDeb{"foo", "amd64", "1", ""}, importDeb{"foo", "i386", "1", ""},
		importDeb{"tool", "amd64", "1", "Source: tool\nMulti-Arch: foreign\n"})
	f.command("verbeek", "reprepro", "export")
	f.add("upstream", "sid", "2", importDeb{"foo", "amd64", "2", ""}, importDeb{"foo", "i386", "2", "Depends: tool\n"})
	require.NoError(t, f.run(nil), f.log)
	assert.Equal(t, []string{"amd64 foo 2", "amd64 tool 1", "i386 foo 2", "source foo 2"}, f.published())
}

func TestImport_DowngradeReplacesEveryArchitecture(t *testing.T) {
	f := newImportFixture(t, "amd64 arm64")
	f.add("verbeek", "verbeek", "2", importDeb{"foo", "amd64", "2", ""}, importDeb{"foo", "arm64", "2", ""}, importDeb{"foo-data", "all", "2", ""})
	f.add("upstream", "sid", "1", importDeb{"foo", "amd64", "1", ""}, importDeb{"foo", "arm64", "1", ""}, importDeb{"foo-data", "all", "1", ""})
	require.NoError(t, f.run(nil), f.log)
	assert.Equal(t, []string{
		"amd64 foo 1", "amd64 foo-data 1", "arm64 foo 1", "arm64 foo-data 1", "source foo 1",
	}, f.published())
}

func TestSplitArchitectures(t *testing.T) {
	archs, err := splitArchitectures("arm64 amd64 i386 source", "amd64 arm64 source")
	require.NoError(t, err)
	assert.Equal(t, importArchitectures{primary: "amd64", full: []string{"arm64", "amd64"}, partial: []string{"i386"}}, archs)

	archs, err = splitArchitectures("arm64 source", "")
	require.NoError(t, err)
	assert.Equal(t, importArchitectures{primary: "arm64", full: []string{"arm64"}}, archs)

	_, err = splitArchitectures("i386 source", "amd64 source")
	assert.Error(t, err)
}

func TestBuildArchitectures(t *testing.T) {
	previous := irgshConfig
	defer func() { irgshConfig = previous }()
	irgshConfig.Repo = config.RepoConfig{Workdir: t.TempDir(), DistCodename: "verbeek", DistSupportedArchitectures: "amd64 arm64 source"}
	conf := filepath.Join(irgshConfig.Repo.Workdir, "verbeek", "conf")
	require.NoError(t, os.MkdirAll(conf, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(conf, "distributions"),
		[]byte("Codename: verbeek\nArchitectures: amd64 arm64 i386 source\n"), 0644))

	for configured, want := range map[string]string{
		"": "amd64", "amd64 arm64": "amd64 arm64", "arm64": "arm64", "amd64 i386": "amd64", "riscv64": "amd64",
	} {
		irgshConfig.Repo.BuildArchitectures = configured
		assert.Equal(t, want, buildArchitectures(), configured)
	}
}
