package usecase

import (
	"context"
	b64 "encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/blankon/irgsh-go/internal/cli/domain"

	"github.com/google/uuid"
)

// safeDebianName matches safe Debian package names and version strings.
// Rejects shell metacharacters while allowing all valid Debian identifiers.
var safeDebianName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.+~:-]*$`)

// sq shell-quotes a string by wrapping it in single quotes with proper escaping.
func sq(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func (u *CLIUsecase) SubmitPackage(ctx context.Context, params domain.SubmitParams) (domain.SubmitResponse, error) {
	cfg, err := u.config.Load()
	if err != nil {
		return domain.SubmitResponse{}, fmt.Errorf("%w: %w", ErrConfigMissing, err)
	}

	// Defaults
	component := params.Component
	if component == "" {
		component = "main"
	}
	packageBranch := params.PackageBranch
	if packageBranch == "" {
		packageBranch = "master"
	}
	sourceBranch := params.SourceBranch
	if sourceBranch == "" {
		sourceBranch = "master"
	}

	if params.Dist == "" {
		return domain.SubmitResponse{}, errors.New("--dist is required")
	}

	// Validate URLs
	if params.SourceURL != "" {
		srcURL, err := url.Parse(params.SourceURL)
		if err != nil || srcURL.Host == "" || (srcURL.Scheme != "http" && srcURL.Scheme != "https") {
			return domain.SubmitResponse{}, errors.New("--source must be a valid http or https URL")
		}
	}
	if params.PackageURL == "" {
		return domain.SubmitResponse{}, errors.New("--package should not be empty")
	}
	if pkgURL, err := url.Parse(params.PackageURL); err != nil || pkgURL.Host == "" || (pkgURL.Scheme != "http" && pkgURL.Scheme != "https") {
		return domain.SubmitResponse{}, errors.New("--package must be a valid http or https URL")
	}

	// Validate chief connectivity (unless ignoring checks)
	if !params.IgnoreChecks {
		versionResp, err := u.chief.GetVersion(ctx)
		if err != nil {
			return domain.SubmitResponse{}, fmt.Errorf("failed to connect to chief: %w", err)
		}
		if versionResp.Version != u.version {
			return domain.SubmitResponse{}, fmt.Errorf("client version mismatch: local=%s, chief=%s. Please update your irgsh-cli", u.version, versionResp.Version)
		}
	}

	// Experimental prompt
	isExperimental := params.IsExperimental
	if !isExperimental {
		confirmed, err := u.prompter.Confirm("Experimental flag is not set which means the package will be injected to official dev repository. Are you sure you want to continue to submit and build this package?")
		if err != nil {
			return domain.SubmitResponse{}, err
		}
		if !confirmed {
			return domain.SubmitResponse{}, errors.New("submission cancelled by user")
		}
	}

	tmpID := uuid.New().String()
	tmpBase, err := tmpBaseDir()
	if err != nil {
		return domain.SubmitResponse{}, err
	}
	tmpDir := filepath.Join(tmpBase, tmpID)
	defer os.RemoveAll(tmpDir)
	defer os.Remove(filepath.Join(tmpBase, tmpID+".tar.gz"))

	var downloadableTarballURL string
	if params.SourceURL != "" {
		fmt.Println("sourceUrl: " + params.SourceURL)
		err = u.repoSync.Sync(params.SourceURL, sourceBranch, filepath.Join(tmpDir, "source"))
		if err != nil {
			// Only fall back to tarball download if the repo/branch was not found.
			// Other errors (e.g. network, permission) should propagate immediately.
			if !errors.Is(err, domain.ErrRepoOrBranchNotFound) {
				return domain.SubmitResponse{}, err
			}
			log.Println(err)
			// Try as downloadable tarball
			downloadableTarballURL = strings.TrimSuffix(params.SourceURL, "\n")
			log.Println("Downloading the tarball " + downloadableTarballURL)
			dlReq, dlErr := http.NewRequestWithContext(ctx, http.MethodGet, downloadableTarballURL, nil)
			if dlErr != nil {
				return domain.SubmitResponse{}, dlErr
			}
			dlClient := &http.Client{Timeout: 5 * time.Minute}
			resp, dlErr := dlClient.Do(dlReq)
			if dlErr != nil {
				return domain.SubmitResponse{}, dlErr
			}
			defer resp.Body.Close()

			if mkErr := os.MkdirAll(tmpDir, 0755); mkErr != nil {
				return domain.SubmitResponse{}, mkErr
			}

			tarballName := path.Base(downloadableTarballURL)
			out, createErr := os.Create(filepath.Join(tmpDir, tarballName))
			if createErr != nil {
				return domain.SubmitResponse{}, createErr
			}
			defer out.Close()
			if _, cpErr := out.ReadFrom(resp.Body); cpErr != nil {
				return domain.SubmitResponse{}, cpErr
			}
		}
	}
	fmt.Println("packageUrl: " + params.PackageURL)

	// Clone package repo
	err = u.repoSync.Sync(params.PackageURL, packageBranch, filepath.Join(tmpDir, "package"))
	if err != nil {
		return domain.SubmitResponse{}, err
	}

	packageDir := filepath.Join(tmpDir, "package")
	controlPath := filepath.Join(packageDir, "debian", "control")
	changelogPath := filepath.Join(packageDir, "debian", "changelog")

	// Extract metadata
	log.Println("Getting package name...")
	packageName, err := u.debian.ExtractPackageName(controlPath)
	if err != nil {
		return domain.SubmitResponse{}, err
	}
	if packageName == "" {
		return domain.SubmitResponse{}, errors.New("repository does not contain debian spec directory")
	}
	if !safeDebianName.MatchString(packageName) {
		return domain.SubmitResponse{}, fmt.Errorf("invalid package name %q: contains unsafe characters", packageName)
	}
	log.Println("Package name: " + packageName)

	log.Println("Getting package version...")
	packageVersion, err := u.debian.ExtractVersion(changelogPath)
	if err != nil {
		return domain.SubmitResponse{}, err
	}
	if !safeDebianName.MatchString(packageVersion) {
		return domain.SubmitResponse{}, fmt.Errorf("invalid package version %q: contains unsafe characters", packageVersion)
	}
	log.Println("Package version: " + packageVersion)

	log.Println("Getting package extended version...")
	packageExtendedVersion, err := u.debian.ExtractExtendedVersion(changelogPath)
	if err != nil {
		return domain.SubmitResponse{}, err
	}
	if packageExtendedVersion == packageVersion {
		packageExtendedVersion = ""
	}
	if packageExtendedVersion != "" && !safeDebianName.MatchString(packageExtendedVersion) {
		return domain.SubmitResponse{}, fmt.Errorf("invalid package extended version %q: contains unsafe characters", packageExtendedVersion)
	}
	log.Println("Package extended version: " + packageExtendedVersion)

	log.Println("Getting package last maintainer...")
	packageLastMaintainer, err := u.debian.ExtractChangelogMaintainer(changelogPath)
	if err != nil {
		return domain.SubmitResponse{}, err
	}
	log.Println(packageLastMaintainer)

	log.Println("Getting uploaders...")
	uploaders, err := u.debian.ExtractUploaders(controlPath)
	if err != nil {
		return domain.SubmitResponse{}, err
	}

	// Get maintainer identity from GPG key
	log.Println("Getting maintainer identity...")
	maintainerIdentity, err := u.gpg.GetIdentity(cfg.MaintainerSigningKey)
	if err != nil {
		return domain.SubmitResponse{}, err
	}

	// Validate identity matches
	if !params.IgnoreChecks {
		if strings.TrimSpace(uploaders) != strings.TrimSpace(maintainerIdentity) {
			log.Println("The uploader in the debian/control: " + uploaders)
			log.Println("Your signing key identity: " + maintainerIdentity)
			return domain.SubmitResponse{}, errors.New("the uploaders value in the debian/control does not matched with your identity")
		}
		if strings.TrimSpace(packageLastMaintainer) != strings.TrimSpace(maintainerIdentity) {
			log.Println("The last maintainer in the debian/changelog: " + packageLastMaintainer)
			log.Println("Your signing key identity: " + maintainerIdentity)
			return domain.SubmitResponse{}, errors.New("the last maintainer in the debian/changelog does not matched with your identity")
		}
	}

	// A native source package may not have a Debian revision. Whether
	// dpkg-source treats that as a warning or an error depends on the dpkg
	// version and vendor of the machine running it, so a package that builds
	// here can still be rejected inside the builder's chroot. Catch it now.
	if !params.IgnoreChecks {
		if err := checkNativeVersion(packageDir, packageExtendedVersion); err != nil {
			return domain.SubmitResponse{}, err
		}
	}

	if !params.IgnoreChecks {
		if err := checkChangelogSourceName(changelogPath, packageName); err != nil {
			return domain.SubmitResponse{}, err
		}
		if downloadableTarballURL != "" {
			if err := checkTarballVersion(downloadableTarballURL, packageVersion); err != nil {
				return domain.SubmitResponse{}, err
			}
		}
	}

	// Determine package name with version
	packageNameVersion := packageName + "-" + packageVersion
	if packageExtendedVersion != "" {
		packageNameVersion += "-" + packageExtendedVersion
	}

	// Create orig tarball from source if provided (not a downloadable tarball)
	if params.SourceURL != "" && downloadableTarballURL == "" {
		origFileName := packageName + "_" + strings.Split(packageVersion, "-")[0]
		log.Println("Creating orig tarball...")
		cmdStr := fmt.Sprintf(
			"cd %s && mkdir -p tmp && mv source tmp && cd tmp && mv source %s-%s && tar cfJ %s.orig.tar.xz %s-%s && rm -rf %s-%s && mv *.xz .. && cd .. && rm -rf tmp",
			sq(tmpDir), packageName, packageVersion,
			origFileName, packageName, packageVersion,
			packageName, packageVersion,
		)
		if _, shellErr := u.shell.Output(cmdStr); shellErr != nil {
			return domain.SubmitResponse{}, fmt.Errorf("failed to create orig tarball: %w", shellErr)
		}
	}

	// Rename package dir for debuild
	log.Println("Renaming workdir...")
	renameCmd := fmt.Sprintf("cd %s && mv package %s", sq(tmpDir), packageNameVersion)
	if err := u.shell.Run(renameCmd); err != nil {
		return domain.SubmitResponse{}, fmt.Errorf("failed to rename workdir: %w", err)
	}

	workDir := filepath.Join(tmpDir, packageNameVersion)

	// dpkg-source --build
	log.Println("Building source package...")
	if err := u.debian.BuildSource(workDir); err != nil {
		return domain.SubmitResponse{}, fmt.Errorf("dpkg-source failed: %w", err)
	}

	// debsign
	log.Println("Signing the dsc file...")
	if err := u.debian.Sign(tmpDir, cfg.MaintainerSigningKey); err != nil {
		return domain.SubmitResponse{}, fmt.Errorf("debsign failed: %w", err)
	}

	// Verify the package builds before handing it to the build farm.
	if !params.SkipLocalBuild {
		if err := u.verifyLocalBuild(tmpDir, workDir); err != nil {
			return domain.SubmitResponse{}, err
		}
	} else {
		log.Println("Skipping local build verification (--skip-local-build)")
	}

	// dpkg-genchanges
	//
	// This is a source-only upload: the binary packages are built remotely by
	// irgsh-builder from the .dsc, so no .buildinfo is generated here (it is
	// meaningless without local binary artifacts, and building them locally
	// would require every build dependency on the maintainer's machine).
	log.Println("Generating source changes file...")
	dscMatches, err := filepath.Glob(filepath.Join(tmpDir, "*.dsc"))
	if err != nil {
		return domain.SubmitResponse{}, fmt.Errorf("failed to find .dsc file: %w", err)
	}
	if len(dscMatches) == 0 {
		return domain.SubmitResponse{}, errors.New("no .dsc file found after dpkg-source")
	}
	dscBase := strings.TrimSuffix(filepath.Base(dscMatches[0]), ".dsc")
	genchangesCmd := fmt.Sprintf("cd %s && dpkg-genchanges -S > %s", sq(workDir), sq(filepath.Join(tmpDir, dscBase+"_source.changes")))
	if err := u.shell.RunInteractive(genchangesCmd); err != nil {
		return domain.SubmitResponse{}, fmt.Errorf("dpkg-genchanges failed: %w", err)
	}

	// Lintian
	if !params.IgnoreChecks {
		log.Println("Lintian test...")
		lintianCmd := fmt.Sprintf("cd %s && lintian --profile blankon 2>&1", sq(workDir))
		lintianOut, lintianErr := u.shell.Output(lintianCmd)
		log.Println(lintianOut)
		if lintianErr != nil || strings.Contains(lintianOut, "E:") {
			return domain.SubmitResponse{}, errors.New("failed to pass lintian")
		}
	}

	// Move signed files
	log.Println("Moving generated files to signed dir...")
	moveCmd := fmt.Sprintf("cd %s && mkdir signed && mv *.dsc ./signed/ && mv *.changes ./signed/", sq(tmpDir))
	if err := u.shell.Run(moveCmd); err != nil {
		return domain.SubmitResponse{}, err
	}
	// .xz files only exist for source-built packages; ignore if absent
	_ = u.shell.Run(fmt.Sprintf("cd %s && mv *.xz ./signed/", sq(tmpDir)))

	// Clean up package dir
	log.Println("Cleaning up...")
	if err := u.shell.Run("rm -rf " + sq(filepath.Join(tmpDir, "package"))); err != nil {
		return domain.SubmitResponse{}, err
	}

	// Compress
	log.Println("Compressing...")
	compressCmd := fmt.Sprintf("cd %s && tar -zcvf ../%s.tar.gz .", sq(tmpDir), tmpID)
	if err := u.shell.Run(compressCmd); err != nil {
		return domain.SubmitResponse{}, err
	}

	// Build submission
	submission := domain.Submission{
		Dist:                   params.Dist,
		Architectures:          params.Architectures,
		PackageName:            packageName,
		PackageVersion:         packageVersion,
		PackageExtendedVersion: packageExtendedVersion,
		PackageURL:             params.PackageURL,
		SourceURL:              params.SourceURL,
		Maintainer:             maintainerIdentity,
		MaintainerFingerprint:  cfg.MaintainerSigningKey,
		Component:              component,
		IsExperimental:         isExperimental,
		ForceVersion:           params.ForceVersion,
		PackageBranch:          packageBranch,
		SourceBranch:           sourceBranch,
	}
	jsonByte, err := json.Marshal(submission)
	if err != nil {
		return domain.SubmitResponse{}, fmt.Errorf("failed to marshal submission: %w", err)
	}

	// Sign auth token
	log.Println("Signing auth token...")
	tokenContent := b64.StdEncoding.EncodeToString(jsonByte)
	tokenPath := filepath.Join(tmpDir, "token")
	tokenSigPath := filepath.Join(tmpDir, "token.sig")
	if err := os.WriteFile(tokenPath, []byte(tokenContent), 0600); err != nil {
		return domain.SubmitResponse{}, err
	}
	if err := u.gpg.ClearSign(tokenPath, tokenSigPath, cfg.MaintainerSigningKey); err != nil {
		return domain.SubmitResponse{}, fmt.Errorf("failed to sign auth token: %w", err)
	}

	// Upload
	log.Println("Uploading blob...")
	blobPath := filepath.Join(tmpBase, tmpID+".tar.gz")
	uploadResp, err := u.chief.UploadSubmission(ctx, blobPath, tokenSigPath, func(uploaded, total int64) {
		if total > 0 {
			percentage := float64(uploaded) / float64(total) * 100
			fmt.Printf("\rUploading: %.2f%% (%d/%d bytes)", percentage, uploaded, total)
		}
	})
	if err != nil {
		return domain.SubmitResponse{}, fmt.Errorf("upload failed: %w", err)
	}
	fmt.Println()

	// Submit
	submission.Tarball = uploadResp.ID
	log.Println("Submitting...")
	submitResp, err := u.chief.SubmitPackage(ctx, submission)
	if err != nil {
		return domain.SubmitResponse{}, err
	}
	if submitResp.Error != "" {
		return domain.SubmitResponse{}, errors.New(submitResp.Error)
	}

	fmt.Println("Submission succeeded. Pipeline ID:")
	fmt.Println(submitResp.PipelineID)
	if len(submitResp.Builds) > 1 {
		for _, build := range submitResp.Builds {
			if build.Error != "" {
				fmt.Printf("%s: not queued: %s\n", build.Arch, build.Error)
				fmt.Printf("  Retry it with: irgsh-cli retry %s\n", build.PipelineID)
				continue
			}
			fmt.Printf("%s: %s\n", build.Arch, build.PipelineID)
		}
	}
	if len(params.Architectures) > 0 && len(submitResp.Builds) == 0 {
		fmt.Println("Warning: this irgsh-chief is too old to choose architectures, so --arch was ignored")
	}

	// Persist pipeline ID
	if err := u.pipelines.SavePackageID(submitResp.PipelineID); err != nil {
		log.Printf("warning: failed to save pipeline ID: %v", err)
	}

	return submitResp, nil
}

func (u *CLIUsecase) PackageStatus(ctx context.Context, pipelineID string) (domain.PackageStatus, error) {
	if _, err := u.config.Load(); err != nil {
		return domain.PackageStatus{}, fmt.Errorf("%w: %w", ErrConfigMissing, err)
	}

	if pipelineID == "" {
		var err error
		pipelineID, err = u.pipelines.LoadPackageID()
		if err != nil || pipelineID == "" {
			return domain.PackageStatus{}, ErrPipelineIDMissing
		}
	}

	fmt.Println("Checking the status of " + pipelineID + " ...")
	return u.chief.GetPackageStatus(ctx, pipelineID)
}

func (u *CLIUsecase) PackageLog(ctx context.Context, pipelineID string) (buildLog, repoLog string, err error) {
	if _, loadErr := u.config.Load(); loadErr != nil {
		return "", "", fmt.Errorf("%w: %w", ErrConfigMissing, loadErr)
	}

	if pipelineID == "" {
		pipelineID, err = u.pipelines.LoadPackageID()
		if err != nil || pipelineID == "" {
			return "", "", ErrPipelineIDMissing
		}
	}

	fmt.Println("Fetching the logs of " + pipelineID + " ...")

	// Check if pipeline is finished
	status, err := u.chief.GetPackageStatus(ctx, pipelineID)
	if err != nil {
		return "", "", err
	}
	if status.State == "STARTED" {
		return "", "", errors.New("the pipeline is not finished yet")
	}

	buildLog, err = u.chief.FetchLog(ctx, pipelineID+".build.log")
	if err != nil {
		if isHTTPNotFound(err) {
			return "", "", errors.New("builder log is not found. The worker/pipeline may have terminated ungracefully")
		}
		return "", "", err
	}

	repoLog, err = u.chief.FetchLog(ctx, pipelineID+".repo.log")
	if err != nil {
		if isHTTPNotFound(err) {
			return "", "", errors.New("repo log is not found. The worker/pipeline may have terminated ungracefully")
		}
		return "", "", err
	}

	return buildLog, repoLog, nil
}

// verifyLocalBuild builds the package locally so that a package which cannot
// build is rejected here instead of failing later on the build farm.
//
// The build runs in a throwaway copy of the tree: a binary build writes
// debian/files and .deb files, and anything left inside the submission
// directory would be swept into the tarball uploaded to chief.
//
// When the build dependencies are not installed on this machine the local
// build is not possible and is skipped — the builder resolves build
// dependencies inside its pbuilder chroot, so requiring them on every
// maintainer's machine would defeat the point of the build farm.
func (u *CLIUsecase) verifyLocalBuild(tmpDir, workDir string) error {
	// dpkg-buildpackage writes its .deb, .buildinfo and .changes files to the
	// PARENT of the directory it builds in, so the scratch tree has to live
	// outside the submission directory. Inside it, those files would be swept
	// into the tarball uploaded to chief.
	buildRoot := tmpDir + ".localbuild"
	buildDir := filepath.Join(buildRoot, filepath.Base(workDir))
	defer func() {
		_ = u.shell.Run("rm -rf " + sq(buildRoot))
	}()

	if err := u.shell.Run(fmt.Sprintf("rm -rf %s && mkdir -p %s && cp -a %s %s", sq(buildRoot), sq(buildRoot), sq(workDir), sq(buildDir))); err != nil {
		return fmt.Errorf("failed to prepare local build directory: %w", err)
	}

	log.Println("Checking build dependencies...")
	missing, err := u.debian.CheckBuildDeps(buildDir)
	if err != nil {
		return fmt.Errorf("failed to check build dependencies: %w", err)
	}
	if missing != "" {
		log.Println("Build dependencies are not installed on this machine: " + missing)
		log.Println("Skipping the local build verification; the builder will resolve them in its pbuilder chroot.")
		log.Println("To verify locally before submitting, install them with:")
		log.Println("    sudo mk-build-deps -ir debian/control")
		return nil
	}

	log.Println("Verifying the package with a local binary build...")
	if err := u.debian.BuildBinary(buildDir); err != nil {
		return fmt.Errorf("local build failed, so this package would fail on the builder too; "+
			"fix the errors above and resubmit (use --skip-local-build to submit anyway): %w", err)
	}
	log.Println("Local build succeeded.")
	return nil
}

// checkNativeVersion rejects a native source package whose version carries a
// Debian revision.
//
// dpkg-source only warns about this when the vendor allows "fuzzy" native
// sources (Debian does, from dpkg 1.23); older dpkg in the builder's pbuilder
// chroot fails the build outright with:
//
//	dpkg-source: error: can't build with source format '3.0 (native)':
//	native package version may not have a revision
//
// so the maintainer's machine can accept a package the build farm cannot.
func checkNativeVersion(packageDir, packageExtendedVersion string) error {
	if packageExtendedVersion == "" {
		return nil
	}

	format, err := os.ReadFile(filepath.Join(packageDir, "debian", "source", "format"))
	if err != nil {
		// No debian/source/format means format 1.0, which is only native when
		// no .orig tarball is present. Leave that case to dpkg-source.
		return nil
	}
	if !strings.Contains(string(format), "native") {
		return nil
	}

	return fmt.Errorf("debian/source/format is %q but the version has a Debian revision (-%s); "+
		"the builder would reject this with \"native package version may not have a revision\". "+
		"Either drop the revision from debian/changelog or switch to a non-native source format",
		strings.TrimSpace(string(format)), packageExtendedVersion)
}
