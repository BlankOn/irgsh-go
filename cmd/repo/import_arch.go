package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/blankon/irgsh-go/internal/config"
	"github.com/blankon/irgsh-go/pkg/systemutil"
)

type importArchitectures struct {
	primary string
	full    []string
	partial []string
}

func (a importArchitectures) all() []string {
	return append(slices.Clone(a.full), a.partial...)
}

func archiveArchitectures(dist string) (importArchitectures, error) {
	path := filepath.Join(irgshConfig.Repo.Workdir, dist, "conf", "distributions")
	content, err := os.ReadFile(path)
	if err != nil {
		return importArchitectures{}, fmt.Errorf("failed to read the architectures of %s: %w", dist, err)
	}
	for _, paragraph := range strings.Split(string(content), "\n\n") {
		fields := controlFields(paragraph)
		if fields["Codename"] != dist {
			continue
		}
		return splitArchitectures(fields["Architectures"], irgshConfig.Repo.DistSupportedArchitectures)
	}
	return importArchitectures{}, fmt.Errorf("%s does not describe %s", path, dist)
}

func splitArchitectures(published, supported string) (importArchitectures, error) {
	var archs importArchitectures
	configured := strings.Fields(supported)
	for _, arch := range strings.Fields(published) {
		switch {
		case arch == "source":
		case len(configured) == 0 || slices.Contains(configured, arch):
			archs.full = append(archs.full, arch)
		default:
			archs.partial = append(archs.partial, arch)
		}
	}
	if len(archs.full) == 0 {
		return archs, fmt.Errorf("none of the published architectures (%s) is supported by this repo instance (%s)", published, supported)
	}
	archs.primary = archs.full[0]
	if slices.Contains(archs.full, config.DefaultArch) {
		archs.primary = config.DefaultArch
	}
	return archs, nil
}

func supportedArchitectures() string {
	archs, err := archiveArchitectures(irgshConfig.Repo.DistCodename)
	if err != nil {
		return ""
	}
	return strings.Join(archs.full, " ")
}

type availableBinary struct {
	name, version, arch string
}

func selectBinaries(index, source, sourceVersion, arch string, names []string) (selected []availableBinary, outdated bool) {
	var current, other bool
	seen := map[string]bool{}
	for _, paragraph := range strings.Split(index, "\n\n") {
		fields := controlFields(paragraph)
		name, version, binaryArch := fields["Package"], fields["Version"], fields["Architecture"]
		if !slices.Contains(names, name) || (binaryArch != arch && binaryArch != "all") {
			continue
		}
		builtFrom, builtVersion := sourceOfBinary(fields)
		if builtFrom != source {
			continue
		}
		if builtVersion != sourceVersion {
			other = other || binaryArch == arch
			continue
		}
		current = current || binaryArch == arch
		if !seen[name] {
			seen[name] = true
			selected = append(selected, availableBinary{name, version, binaryArch})
		}
	}
	return selected, other && !current
}

func sourceOfBinary(fields map[string]string) (source, version string) {
	source, version = fields["Package"], fields["Version"]
	if field := fields["Source"]; field != "" {
		name, rest, versioned := strings.Cut(field, "(")
		source = strings.TrimSpace(name)
		if versioned {
			version = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), ")"))
		}
	}
	return source, version
}

type importedDeb struct {
	path, name, version, arch, source, sourceVersion string
}

func readImportedDebs(downloads string) ([]importedDeb, error) {
	files, err := filepath.Glob(filepath.Join(downloads, "*.deb"))
	if err != nil {
		return nil, err
	}
	var debs []importedDeb
	for _, file := range files {
		name, version, arch, err := debIdentity(file)
		if err != nil {
			return nil, err
		}
		out, err := systemutil.CmdExec("dpkg-deb --field "+sq(file)+" Package Version Source", "", "")
		if err != nil {
			return nil, fmt.Errorf("failed to read the source of %s: %w", filepath.Base(file), err)
		}
		source, sourceVersion := sourceOfBinary(controlFields(out))
		debs = append(debs, importedDeb{file, name, version, arch, source, sourceVersion})
	}
	return debs, nil
}

func debsOfArch(debs []importedDeb, archs ...string) []importedDeb {
	var matching []importedDeb
	for _, deb := range debs {
		if slices.Contains(archs, deb.arch) {
			matching = append(matching, deb)
		}
	}
	return matching
}

func withoutArch(debs []importedDeb, arch string) (kept []importedDeb, err error) {
	remaining := map[string]bool{}
	for _, deb := range debs {
		if deb.arch != arch {
			kept = append(kept, deb)
			remaining[deb.source] = true
		}
	}
	for _, deb := range debs {
		if !remaining[deb.source] {
			return nil, fmt.Errorf("%s is only available for %s", deb.source, arch)
		}
	}
	return kept, nil
}

func replacedArchitectures(debs []importedDeb, source string, published []string) []string {
	var replaced []string
	for _, deb := range debs {
		if deb.source == source && deb.arch != "all" && !slices.Contains(replaced, deb.arch) {
			replaced = append(replaced, deb.arch)
		}
	}
	if len(replaced) == 0 {
		return published
	}
	return replaced
}

func buildArchitectures() string {
	configured := strings.Fields(irgshConfig.Repo.BuildArchitectures)
	if len(configured) == 0 {
		configured = []string{config.DefaultArch}
	}
	archs, err := archiveArchitectures(irgshConfig.Repo.DistCodename)
	if err != nil {
		log.Printf("Could not check build_architectures against the archive: %v\n", err)
		return strings.Join(configured, " ")
	}
	var published []string
	for _, arch := range configured {
		if slices.Contains(archs.full, arch) {
			published = append(published, arch)
		} else {
			log.Printf("Ignoring %q in build_architectures: this repo instance does not publish it\n", arch)
		}
	}
	if len(published) == 0 {
		return config.DefaultArch
	}
	return strings.Join(published, " ")
}
