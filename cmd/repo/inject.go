package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/blankon/irgsh-go/internal/config"
	"github.com/blankon/irgsh-go/pkg/systemutil"
)

type packageInjection struct {
	logPath        string
	artifactDir    string
	distDir        string
	dist           string
	gnupgDir       string
	component      string
	arch           string
	isExperimental bool
	replace        bool
}

func (p packageInjection) reprepro(args string) string {
	return fmt.Sprintf("mkdir -p %s && cd %s/ && %s reprepro %s", sq(p.distDir), sq(p.distDir), p.gnupgDir, args)
}

func (p packageInjection) run(desc, args string) error {
	_, err := systemutil.CmdExec(p.reprepro("-v -v -v "+args), desc, p.logPath)
	return err
}

type artifactPackages struct {
	dsc           string
	source        string
	sourceVersion string
	debs          []string
	archNames     []string
	allNames      []string
}

func (p packageInjection) readArtifact() (artifactPackages, error) {
	var pkgs artifactPackages
	dscs, err := filepath.Glob(filepath.Join(p.artifactDir, "*.dsc"))
	if err != nil {
		return pkgs, err
	}
	if len(dscs) != 1 {
		return pkgs, fmt.Errorf("expected exactly one .dsc in the artifact, found %d", len(dscs))
	}
	pkgs.dsc = dscs[0]
	if pkgs.source, pkgs.sourceVersion, err = dscIdentity(pkgs.dsc); err != nil {
		return pkgs, err
	}

	if pkgs.debs, err = filepath.Glob(filepath.Join(p.artifactDir, "*.deb")); err != nil {
		return pkgs, err
	}
	if len(pkgs.debs) == 0 {
		return pkgs, fmt.Errorf("the artifact contains no .deb files")
	}
	for _, deb := range pkgs.debs {
		name, _, arch, err := debIdentity(deb)
		if err != nil {
			return pkgs, err
		}
		switch arch {
		case "all":
			pkgs.allNames = append(pkgs.allNames, name)
		case p.arch:
			pkgs.archNames = append(pkgs.archNames, name)
		default:
			return pkgs, fmt.Errorf("%s was built for %q, but this job publishes %q", filepath.Base(deb), arch, p.arch)
		}
	}
	return pkgs, nil
}

func (p packageInjection) sourcePublished(pkgs artifactPackages) (sameVersion, identical bool, err error) {
	content, err := os.ReadFile(pkgs.dsc)
	if err != nil {
		return false, false, err
	}
	sum := sha256.Sum256(content)
	checksum := hex.EncodeToString(sum[:])

	out, err := systemutil.CmdExec(p.reprepro(fmt.Sprintf(
		`-C %s -T dsc --list-format '#${version}\n${Checksums-Sha256}\n' list %s %s`,
		sq(p.component), sq(p.dist), sq(pkgs.source))), "", "")
	if err != nil {
		return false, false, fmt.Errorf("failed to look up the published source %s: %w", pkgs.source, err)
	}
	for _, line := range strings.Split(out, "\n") {
		if line == "#"+pkgs.sourceVersion {
			sameVersion = true
		}
		if strings.HasPrefix(strings.TrimSpace(line), checksum+" ") {
			identical = true
		}
	}
	return sameVersion, identical, nil
}

func (p packageInjection) removeExisting(pkgs artifactPackages, keepSource bool) error {
	if !keepSource {
		if err := p.run("Removing the existing source package "+pkgs.source,
			fmt.Sprintf("-T dsc remove %s %s", sq(p.dist), sq(pkgs.source))); err != nil {
			return err
		}
	}

	filter := fmt.Sprintf("$Source (== %s), $SourceVersion (== %s), Architecture (== %s)",
		pkgs.source, pkgs.sourceVersion, p.arch)
	if err := p.run(fmt.Sprintf("Removing the existing %s packages built from %s %s", p.arch, pkgs.source, pkgs.sourceVersion),
		fmt.Sprintf("-A %s -T deb removefilter %s %s", sq(p.arch), sq(p.dist), sq(filter))); err != nil {
		return err
	}
	if len(pkgs.archNames) > 0 {
		if err := p.run("Removing the existing "+p.arch+" packages this job replaces",
			fmt.Sprintf("-A %s -T deb remove %s %s", sq(p.arch), sq(p.dist), quoteAll(pkgs.archNames))); err != nil {
			return err
		}
	}
	if len(pkgs.allNames) > 0 {
		return p.run("Removing the existing architecture-independent packages this job replaces",
			fmt.Sprintf("-T deb remove %s %s", sq(p.dist), quoteAll(pkgs.allNames)))
	}
	return nil
}

func (p packageInjection) inject() (failedStep string, err error) {
	pkgs, err := p.readArtifact()
	if err != nil {
		return "Failed to read the artifact", err
	}
	sameVersion, identical, err := p.sourcePublished(pkgs)
	if err != nil {
		return "Failed to check the published source package", err
	}

	if p.replace {
		if err := p.removeExisting(pkgs, identical); err != nil {
			return "Failed to remove the existing packages", err
		}
		sameVersion = identical
	}

	options := "--component " + sq(p.component)
	sourceOptions := options
	if p.isExperimental {
		sourceOptions += " --ignore=wrongdistribution"
	}
	if !sameVersion {
		sourceOptions += " --nothingiserror"
	}
	if err := p.run("Injecting the dsc file from artifact to the repository",
		fmt.Sprintf("%s includedsc %s %s", sourceOptions, sq(p.dist), sq(pkgs.dsc))); err != nil {
		return "Failed to inject dsc file", err
	}
	if err := p.run("Injecting the deb files from artifact to the repository",
		fmt.Sprintf("--nothingiserror %s includedeb %s %s", options, sq(p.dist), quoteAll(pkgs.debs))); err != nil {
		return "Failed to inject deb files", err
	}
	return "", nil
}

func quoteAll(values []string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = sq(value)
	}
	return strings.Join(quoted, " ")
}

func jobArch(raw map[string]interface{}) string {
	if arch, _ := raw["arch"].(string); arch != "" {
		return arch
	}
	return config.DefaultArch
}
