package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/blankon/irgsh-go/internal/logstream"
	"github.com/blankon/irgsh-go/internal/notification"
	"github.com/blankon/irgsh-go/pkg/systemutil"
)

// importSubmission mirrors internal/chief/domain.ImportSubmission. Unlike the
// build and repo tasks, which read their payload out of a map, an import job
// has enough structure to be worth unmarshalling properly.
type importSubmission struct {
	TaskUUID  string `json:"taskUUID"`
	SourceURL string `json:"sourceUrl"`
	// Dist is which of our distributions this import is destined for. It's
	// what routed this task to this repo instance's queue in the first place;
	// kept here only to detect a misrouted task defensively.
	Dist string `json:"dist"`
	// SourceDist is the suite in the source repository to fetch from.
	SourceDist string `json:"sourceDist"`
	// TargetDist is how a chief older than 2.2.0 named our distribution, back
	// when Dist meant the source suite. normalize folds it into the current
	// fields; nothing else should read it.
	TargetDist      string   `json:"targetDist,omitempty"`
	SourceComponent string   `json:"sourceComponent"`
	PackageNames    []string `json:"packageNames"`
	Component       string   `json:"component"`
	IsExperimental  bool     `json:"isExperimental"`
	ForceVersion    bool     `json:"forceVersion"`
	Insecure        bool     `json:"insecure"`
	// KeyringPath is an optional keyring on the worker to verify the source
	// repository against, for a repo whose key is not installed system wide.
	KeyringPath string `json:"keyringPath"`
	Maintainer  string `json:"maintainer"`
	// DryRun fetches and checks the packages without injecting them.
	DryRun bool `json:"dryRun"`
	// IgnoreDependencies imports even when the dependency check fails.
	IgnoreDependencies bool `json:"ignoreDependencies"`
}

// normalize rewrites the payload of an older chief into the current field
// shape. Up to 2.1.0 an import named the source suite in "dist" and our
// distribution in "targetDist"; they were swapped so that "dist" names the
// target, as it does in every other task. See domain.ImportSubmission.
func (s *importSubmission) normalize() {
	if s.SourceDist == "" && s.TargetDist != "" {
		s.SourceDist = s.Dist
		s.Dist = s.TargetDist
	}
	s.TargetDist = ""
}

func uploadImportLog(logPath string, id string) {
	if info, err := os.Stat(logPath); err != nil {
		fmt.Printf("error: log file %s is not uploadable: %v\n", logPath, err)
		return
	} else {
		fmt.Printf("Uploading log file %s (%d bytes) to %s\n", logPath, info.Size(), irgshConfig.Chief.Address)
	}
	cmdStr := "curl -v -F 'uploadFile=@" + logPath + "' '" + irgshConfig.Chief.Address +
		"/api/v1/log-upload?id=" + id + "&type=import'"
	if _, err := systemutil.CmdExec(cmdStr, "Uploading log file to chief", ""); err != nil {
		fmt.Printf("error: failed to upload log file %s: %v\n", logPath, err)
	}
}

// Import fetches already built packages from an external Debian repository and
// injects them into our repository.
//
// For every requested binary package it resolves the source package it was
// built from, then pulls that source package (.dsc plus its tarballs) and
// every binary built from it, so the repository ends up with the same
// self-consistent source and binary set a local build would have produced.
func Import(payload string) (err error) {
	var submission importSubmission
	if err = json.Unmarshal([]byte(payload), &submission); err != nil {
		return fmt.Errorf("invalid import payload: %w", err)
	}
	submission.normalize()
	taskUUID := submission.TaskUUID

	// Registered before the checks below, so a rejected or unloggable task
	// still reports itself rather than failing silently.
	jobInfo := notification.JobNotificationInfo{
		PackageName:    strings.Join(submission.PackageNames, " "),
		Maintainer:     submission.Maintainer,
		Dist:           irgshConfig.Repo.DistCodename,
		Component:      submission.Component,
		IsExperimental: submission.IsExperimental,
		SourceURL:      submission.SourceURL,
	}
	// An import can be stopped for as long as it is only downloading and
	// checking; the injection at the end is protected separately below.
	job := cancelWatcher.Guard(taskUUID)
	defer job.Release()
	ctx := job.Context()

	// Set only where the job actually stops. A cancellation arriving once the
	// injection is under way is ignored, and reporting it as a cancellation
	// would misdescribe an import that went on to publish.
	canceled := false

	defer func() {
		switch {
		case canceled:
			sendImportNotification(taskUUID, "CANCELED", jobInfo)
		case err != nil:
			sendImportNotification(taskUUID, "FAILED", jobInfo)
		default:
			sendImportNotification(taskUUID, "SUCCESS", jobInfo)
		}
	}()

	if submission.Dist != "" && submission.Dist != irgshConfig.Repo.DistCodename {
		err = fmt.Errorf("import task targeted dist %q but this repo instance serves %q",
			submission.Dist, irgshConfig.Repo.DistCodename)
		return
	}

	workdir := filepath.Join(irgshConfig.Repo.Workdir, "imports", taskUUID)
	logPath := filepath.Join(workdir, "import.log")
	if prepErr := systemutil.PrepareLogFile(logPath); prepErr != nil {
		err = fmt.Errorf("unable to prepare log file %s: %w", logPath, prepErr)
		return
	}
	stopLogStream := logstream.Mirror(logPublisher, taskUUID, "import", logPath)
	defer stopLogStream()

	// fail ends the job. A cancelled import has not failed: the commands it
	// was running were killed on purpose, so their errors describe the
	// killing rather than the packages.
	fail := func(stage string, cause error) error {
		if job.Requested() {
			canceled = true
			systemutil.WriteLog(logPath, "[ IMPORT CANCELED ] "+stage+" was stopped on request")
			uploadImportLog(logPath, taskUUID)
			return errCanceled
		}
		systemutil.WriteLog(logPath, "[ IMPORT FAILED ] "+stage+": "+systemutil.FailureSummary(cause))
		uploadImportLog(logPath, taskUUID)
		return cause
	}

	if job.Requested() {
		err = errCanceled
		return fail("The import", err)
	}

	systemutil.WriteLog(logPath, fmt.Sprintf(
		"##### Importing %s\n##### from %s (%s/%s) into %s/%s",
		strings.Join(submission.PackageNames, ", "),
		submission.SourceURL, submission.SourceDist, submission.SourceComponent,
		irgshConfig.Repo.DistCodename+experimentalSuffix(submission.IsExperimental), submission.Component))

	archs, err := archiveArchitectures(irgshConfig.Repo.DistCodename + experimentalSuffix(submission.IsExperimental))
	if err != nil {
		return fail("Failed to determine the architectures to import", err)
	}
	systemutil.WriteLog(logPath, "##### Architectures: "+strings.Join(archs.full, ", "))
	if len(archs.partial) > 0 {
		systemutil.WriteLog(logPath, "##### Only refreshing packages already published for: "+strings.Join(archs.partial, ", "))
	}

	apt := newAptSandbox(ctx, workdir, submission, archs)
	if err = apt.prepare(logPath); err != nil {
		return fail("Failed to prepare the source repository", err)
	}

	sources, err := apt.resolveSourcePackages(logPath, submission.PackageNames)
	if err != nil {
		return fail("Failed to resolve source packages", err)
	}
	systemutil.WriteLog(logPath, "##### Source packages to import: "+strings.Join(sources, ", "))

	metadata := map[string]sourceMeta{}
	for _, source := range sources {
		if err = apt.fetchSource(logPath, source); err != nil {
			return fail("Failed to fetch source package "+source, err)
		}
		metadata[source] = apt.sourceMetadata(logPath, source)
		binaries, binErr := apt.binariesOf(logPath, source)
		if binErr != nil {
			return fail("Failed to list the binaries of "+source, binErr)
		}
		if err = apt.fetchBinaries(logPath, source, binaries); err != nil {
			return fail("Failed to fetch binaries of "+source, err)
		}
	}

	debs, err := readImportedDebs(apt.downloads)
	if err != nil {
		return fail("Failed to list the downloaded packages", err)
	}
	if len(debs) == 0 {
		err = fmt.Errorf("no binary packages were downloaded from %s", submission.SourceURL)
		return fail("Nothing was downloaded", err)
	}

	// Check the packages against the repository they are going into before
	// they go into it.
	for _, arch := range archs.all() {
		checked := debsOfArch(debs, arch)
		if arch == archs.primary {
			checked = debsOfArch(debs, arch, "all")
		}
		if len(checked) == 0 {
			continue
		}
		depErr := checkDependencies(ctx, logPath, workdir, submission, archs, arch, debs, checked)
		if depErr == nil {
			systemutil.WriteLog(logPath, "##### Dependency check passed: the imported "+arch+" packages are installable")
			continue
		}
		if job.Requested() {
			err = depErr
			return fail("The dependency check", depErr)
		}
		systemutil.WriteLog(logPath, "##### The imported "+arch+" packages cannot be installed on top of "+
			irgshConfig.Repo.DistCodename+experimentalSuffix(submission.IsExperimental)+
			" and its upstream distribution. See the unmet dependencies above.")
		if submission.IgnoreDependencies {
			systemutil.WriteLog(logPath, "##### Importing anyway (--ignore-dependencies)")
			continue
		}
		if arch != archs.primary {
			kept, dropErr := withoutArch(debs, arch)
			if dropErr == nil {
				debs = kept
				systemutil.WriteLog(logPath, "##### SKIPPED: "+arch+" keeps the packages it already has; "+
					"the other architectures are imported")
				continue
			}
		}
		systemutil.WriteLog(logPath, "##### Import it anyway with: irgsh-cli import --ignore-dependencies ...")
		err = depErr
		return fail("The imported packages have unmet dependencies", depErr)
	}

	if submission.DryRun {
		systemutil.WriteLog(logPath, "[ IMPORT DONE ] Dry run: nothing was injected into the repository")
		uploadImportLog(logPath, taskUUID)
		return nil
	}

	// Past this point the job stops being interruptible: injection is
	// reprepro, and killing reprepro - during an export above all - can leave
	// the repository database corrupted. A cancellation arriving now is
	// recorded but the injection is allowed to finish.
	job.Uninterruptible()
	if job.Requested() {
		canceled = true
		systemutil.WriteLog(logPath, "[ IMPORT CANCELED ] Cancelled before anything was injected into the repository")
		uploadImportLog(logPath, taskUUID)
		err = errCanceled
		return err
	}

	if err = injectImportedFiles(logPath, workdir, submission, metadata, archs, debs); err != nil {
		return fail("Failed to inject the imported packages", err)
	}

	// A cancellation that arrived once injection was under way was ignored on
	// purpose. Say so, rather than leaving a maintainer to wonder why the
	// packages they cancelled are in the repository.
	if job.Requested() {
		systemutil.WriteLog(logPath, "##### The cancellation arrived after the repository injection had started "+
			"and was ignored: interrupting reprepro can corrupt the repository database")
	}

	systemutil.WriteLog(logPath, "[ IMPORT DONE ]")
	uploadImportLog(logPath, taskUUID)
	return nil
}

func sendImportNotification(taskUUID, status string, jobInfo notification.JobNotificationInfo) {
	notification.SendJobNotification(irgshConfig.Notification.WebhookURL, "Import", taskUUID, status, jobInfo)
}

func experimentalSuffix(isExperimental bool) string {
	if isExperimental {
		return "-experimental"
	}
	return ""
}

// aptSandbox is a self-contained apt root pointing at one external
// repository, so importing never touches the worker's own apt configuration.
type aptSandbox struct {
	// ctx is the job's, so cancelling an import stops the fetch it is in the
	// middle of instead of waiting out a whole archive.
	ctx        context.Context
	root       string
	downloads  string
	submission importSubmission
	archs      importArchitectures
}

func newAptSandbox(ctx context.Context, workdir string, submission importSubmission, archs importArchitectures) *aptSandbox {
	return &aptSandbox{
		ctx:        ctx,
		root:       filepath.Join(workdir, "apt"),
		downloads:  filepath.Join(workdir, "files"),
		submission: submission,
		archs:      archs,
	}
}

// aptOpts points every apt directory at the sandbox.
func (a *aptSandbox) aptOpts() string {
	return a.archOpts(a.archs.primary)
}

func (a *aptSandbox) archOpts(arch string, foreign ...string) string {
	return aptOptsFor(a.root, a.submission.Insecure, arch, foreign...)
}

// aptOptsFor points every apt directory at an isolated root.
func aptOptsFor(root string, insecure bool, arch string, foreign ...string) string {
	opts := []string{
		"-o APT::Architecture=" + sq(arch),
		"-o APT::Architectures=" + sq(strings.Join(append([]string{arch}, foreign...), ",")),
		"-o Dir::Etc::sourcelist=" + sq(filepath.Join(root, "sources.list")),
		"-o Dir::Etc::sourceparts=/dev/null",
		"-o Dir::State=" + sq(filepath.Join(root, "state")),
		"-o Dir::State::status=" + sq(filepath.Join(root, "state", "status")),
		"-o Dir::Cache=" + sq(filepath.Join(root, "cache")),
		// Verify against the keyrings collected in prepare(), which is what
		// makes importing from a Debian mirror work out of the box.
		"-o Dir::Etc::trustedparts=" + sq(filepath.Join(root, "trusted.gpg.d")),
		// The sandbox's own pinning, never the host's /etc/apt/preferences.
		"-o Dir::Etc::preferences=" + sq(filepath.Join(root, "preferences")),
		"-o Dir::Etc::preferencesparts=" + sq(filepath.Join(root, "preferences.d")),
		"-o APT::Get::List-Cleanup=false",
		"-o Acquire::Languages=none",
		// apt drops to the _apt user for downloads, which cannot read the
		// job's work directory; without this every fetch warns about running
		// unsandboxed.
		"-o APT::Sandbox::User=root",
	}
	if insecure {
		// Explicitly requested by the maintainer with --insecure.
		opts = append(opts,
			"-o Acquire::AllowInsecureRepositories=true",
			"-o Acquire::AllowDowngradeToInsecureRepositories=true",
			"-o APT::Get::AllowUnauthenticated=true",
		)
	}
	return strings.Join(opts, " ")
}

// trustedParts is the sandbox directory holding every keyring apt may verify
// the source repository against.
func (a *aptSandbox) trustedParts() string {
	return filepath.Join(a.root, "trusted.gpg.d")
}

// systemKeyringDirs are the directories searched for installed keyrings.
//
// /etc/apt/trusted.gpg.d alone is not enough: on a derivative like BlankOn it
// holds the distribution's own key, while the Debian archive keys that
// debian-archive-keyring installs live in /usr/share/keyrings and are what
// verifying a Debian mirror needs.
var systemKeyringDirs = []string{"/etc/apt/trusted.gpg.d", "/usr/share/keyrings"}

// collectKeyrings links every keyring found in dirs, plus the optional extra
// keyring file, into dest and reports how many were linked.
func collectKeyrings(dirs []string, extra string, dest string) (int, error) {
	if err := os.MkdirAll(dest, 0755); err != nil {
		return 0, fmt.Errorf("failed to create %s: %w", dest, err)
	}

	link := func(tag, path string) bool {
		// apt only reads keyrings ending in .gpg or .asc.
		if ext := filepath.Ext(path); ext != ".gpg" && ext != ".asc" {
			return false
		}
		// Tag the link with its source directory so two directories holding a
		// keyring of the same name do not collide.
		target := filepath.Join(dest, tag+"-"+filepath.Base(path))
		if _, err := os.Lstat(target); err == nil {
			return false
		}
		return os.Symlink(path, target) == nil
	}

	var linked int
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			// A missing keyring directory is normal, not an error.
			continue
		}
		tag := strings.NewReplacer("/", "_", ".", "_").Replace(strings.Trim(dir, "/"))
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			if link(tag, filepath.Join(dir, entry.Name())) {
				linked++
			}
		}
	}

	if extra != "" {
		if _, err := os.Stat(extra); err != nil {
			return linked, fmt.Errorf("keyring %s is not readable on this worker: %w", extra, err)
		}
		if !link("keyring", extra) {
			return linked, fmt.Errorf("keyring %s could not be used; it must end in .gpg or .asc", extra)
		}
		linked++
	}

	return linked, nil
}

// signatureHint turns apt's signature failure into something a maintainer can
// act on, rather than a bare exit status.
func signatureHint(output string) string {
	if !strings.Contains(output, "NO_PUBKEY") && !strings.Contains(output, "is not signed") {
		return ""
	}

	hint := "##### The source repository could not be verified with the keyrings installed on this worker.\n"
	if keys := missingKeyIDs(output); len(keys) > 0 {
		hint += "##### Missing public key(s): " + strings.Join(keys, ", ") + "\n"
	}
	hint += "##### Fix it in one of these ways:\n" +
		"#####   1. Install the source repository's keyring on the repo worker,\n" +
		"#####      for a Debian mirror: sudo apt-get install debian-archive-keyring\n" +
		"#####      (already installed? it may be too old for this suite: apt-get upgrade it)\n" +
		"#####   2. Point at a keyring explicitly: irgsh-cli import --keyring /usr/share/keyrings/debian-archive-keyring.gpg ...\n" +
		"#####   3. Import without verifying the source at all: irgsh-cli import --insecure ..."
	return hint
}

// missingKeyIDs extracts the key IDs apt reported as unavailable.
func missingKeyIDs(output string) []string {
	var keys []string
	seen := map[string]bool{}
	for _, field := range strings.Fields(output) {
		if !strings.HasPrefix(field, "NO_PUBKEY") {
			continue
		}
		key := strings.TrimPrefix(field, "NO_PUBKEY")
		if key == "" {
			continue
		}
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}

	// "NO_PUBKEY <id>" is two fields; pick up the ids that follow.
	fields := strings.Fields(output)
	for i, field := range fields {
		if field == "NO_PUBKEY" && i+1 < len(fields) {
			key := fields[i+1]
			if !seen[key] {
				seen[key] = true
				keys = append(keys, key)
			}
		}
	}
	return keys
}

// prepareAptRoot lays out an isolated apt root and collects the keyrings it
// verifies against.
func prepareAptRoot(root, keyringPath string, extraDirs ...string) (int, error) {
	dirs := append([]string{
		filepath.Join(root, "state", "lists", "partial"),
		filepath.Join(root, "cache", "archives", "partial"),
		filepath.Join(root, "preferences.d"),
	}, extraDirs...)
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return 0, fmt.Errorf("failed to create %s: %w", dir, err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "state", "status"), nil, 0644); err != nil {
		return 0, fmt.Errorf("failed to create the apt status file: %w", err)
	}
	if err := os.WriteFile(filepath.Join(root, "preferences"), nil, 0644); err != nil {
		return 0, fmt.Errorf("failed to create the apt preferences file: %w", err)
	}
	return collectKeyrings(systemKeyringDirs, keyringPath, filepath.Join(root, "trusted.gpg.d"))
}

func (a *aptSandbox) prepare(logPath string) error {
	keyrings, err := prepareAptRoot(a.root, a.submission.KeyringPath, a.downloads)
	if err != nil {
		return err
	}
	systemutil.WriteLog(logPath, fmt.Sprintf("##### Verifying against %d keyring(s) installed on this worker", keyrings))
	if keyrings == 0 && !a.submission.Insecure {
		return fmt.Errorf("no keyrings are installed on this worker, so %s cannot be verified; "+
			"install the source repository's keyring, pass --keyring, or import with --insecure",
			a.submission.SourceURL)
	}

	trusted := ""
	if a.submission.Insecure {
		trusted = "[trusted=yes] "
	}
	sourcesList := fmt.Sprintf("deb %s%s %s %s\ndeb-src %s%s %s %s\n",
		trusted, a.submission.SourceURL, a.submission.SourceDist, a.submission.SourceComponent,
		trusted, a.submission.SourceURL, a.submission.SourceDist, a.submission.SourceComponent)
	if err := os.WriteFile(filepath.Join(a.root, "sources.list"), []byte(sourcesList), 0644); err != nil {
		return fmt.Errorf("failed to write the sources list: %w", err)
	}
	systemutil.WriteLog(logPath, "##### sources.list\n"+sourcesList)

	out, err := systemutil.CmdExecContext(
		a.ctx,
		fmt.Sprintf("apt-get %s -o APT::Update::Error-Mode=any update", a.archOpts(a.archs.primary, a.otherArchs()...)),
		"Fetching the package indices of the source repository",
		logPath,
	)
	if err != nil {
		if hint := signatureHint(out); hint != "" {
			systemutil.WriteLog(logPath, hint)
		}
		return err
	}
	return nil
}

func (a *aptSandbox) otherArchs() []string {
	var others []string
	for _, arch := range a.archs.all() {
		if arch != a.archs.primary {
			others = append(others, arch)
		}
	}
	return others
}

// resolveSourcePackages maps each requested binary package to the source
// package it was built from, keeping the result de-duplicated and ordered.
func (a *aptSandbox) resolveSourcePackages(logPath string, packages []string) ([]string, error) {
	seen := map[string]bool{}
	var sources []string

	for _, pkg := range packages {
		out, err := systemutil.CmdExecContext(
			a.ctx,
			fmt.Sprintf("apt-cache %s showsrc %s | %s", a.aptOpts(), sq(pkg), firstFieldAwk("Package")),
			"Resolving the source package of "+pkg,
			logPath,
		)
		source := strings.TrimSpace(lastLine(out))
		if err != nil || source == "" {
			return nil, fmt.Errorf("no source package found for %q in %s %s: %w",
				pkg, a.submission.SourceURL, a.submission.SourceDist, err)
		}
		if !seen[source] {
			seen[source] = true
			sources = append(sources, source)
		}
	}

	sort.Strings(sources)
	return sources, nil
}

// sourceMeta is the section and priority reprepro needs to file a source
// package, which a .dsc does not have to carry.
type sourceMeta struct {
	section  string
	priority string
}

// sourceMetadata reads the section and priority of a source package from the
// repository index.
//
// Most .dsc files describe their binaries in Package-List but have no Section
// or Priority of their own, and reprepro then refuses the package with
// "No priority for '<source>', skipping." The index always has both.
func (a *aptSandbox) sourceMetadata(logPath, source string) sourceMeta {
	read := func(field string) string {
		out, err := systemutil.CmdExecContext(
			a.ctx,
			fmt.Sprintf("apt-cache %s showsrc %s | %s", a.aptOpts(), sq(source), firstFieldAwk(field)),
			"Reading the "+strings.ToLower(field)+" of "+source,
			logPath,
		)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(lastLine(out))
	}

	return normalizeSourceMeta(read("Section"), read("Priority"))
}

// normalizeSourceMeta fills in what the index does not give us.
func normalizeSourceMeta(section, priority string) sourceMeta {
	section = strings.TrimSpace(section)
	priority = strings.TrimSpace(priority)

	// Sources indices still carry the legacy "Priority: source", which is not
	// a package priority reprepro can file the package under.
	if priority == "" || priority == "source" {
		priority = "optional"
	}
	if section == "" {
		section = "misc"
	}
	return sourceMeta{section: section, priority: priority}
}

func (a *aptSandbox) fetchSource(logPath, source string) error {
	_, err := systemutil.CmdExecContext(
		a.ctx,
		fmt.Sprintf("cd %s && apt-get %s source --download-only %s", sq(a.downloads), a.aptOpts(), sq(source)),
		"Fetching the source package "+source,
		logPath,
	)
	return err
}

func firstFieldAwk(field string) string {
	return fmt.Sprintf(`awk '!n && /^%s:/ {print $2; n=1}'`, field)
}

// binaryFieldAwk prints the Binary field of the first paragraph apt-cache
// showsrc prints, continuation lines included. A large source wraps that
// field over several lines - libreoffice lists some 200 binaries on five -
// and reading only the "Binary:" line itself silently dropped every binary
// past the first line (libreoffice-report-builder-bin, ure, the libuno
// libraries). It reads to the end rather than exiting early, so apt-cache is
// never cut off with SIGPIPE under pipefail.
const binaryFieldAwk = `awk '!done && /^Binary:/ {p=1; sub(/^Binary:[ \t]*/, ""); print; next} p && /^[ \t]/ {print; next} p {p=0; done=1}'`

// binariesOf lists the binary packages built from a source package.
func (a *aptSandbox) binariesOf(logPath, source string) ([]string, error) {
	out, err := systemutil.CmdExecContext(
		a.ctx,
		fmt.Sprintf("apt-cache %s showsrc %s | "+binaryFieldAwk+" | tr -d ' \\t' | tr ',' '\\n'",
			a.aptOpts(), sq(source)),
		"Listing the binary packages built from "+source,
		logPath,
	)
	if err != nil {
		return nil, err
	}

	var binaries []string
	for _, line := range strings.Split(out, "\n") {
		name := strings.TrimSpace(line)
		if name != "" {
			binaries = append(binaries, name)
		}
	}
	if len(binaries) == 0 {
		return nil, fmt.Errorf("source package %s lists no binary packages", source)
	}
	return binaries, nil
}

func (a *aptSandbox) fetchBinaries(logPath, source string, binaries []string) error {
	version, err := a.fetchedVersion(source)
	if err != nil {
		return err
	}

	fetched := map[string]bool{}
	for _, arch := range append([]string{a.archs.primary}, a.otherArchs()...) {
		wanted := binaries
		if slices.Contains(a.archs.partial, arch) {
			if wanted = a.publishedBinaries(source, arch); len(wanted) == 0 {
				continue
			}
		}

		index, showErr := systemutil.CmdExecContext(a.ctx,
			fmt.Sprintf("apt-cache %s show %s", a.archOpts(arch), quoteAll(wanted)),
			fmt.Sprintf("Listing the %s packages of %s", arch, source), "")
		if a.ctx.Err() != nil {
			return showErr
		}
		selected, outdated := selectBinaries(index, source, version, arch, wanted)
		if outdated {
			if arch == a.archs.primary {
				return fmt.Errorf("%s %s is not built for %s yet in the source repository", source, version, arch)
			}
			systemutil.WriteLog(logPath, fmt.Sprintf("##### SKIPPED: %s %s is not built for %s yet in the source repository; "+
				"%s keeps the packages it already has", source, version, arch, arch))
		}

		var targets []string
		for _, binary := range selected {
			if binary.arch == "all" && fetched[binary.name] {
				continue
			}
			fetched[binary.name] = true
			targets = append(targets, binary.name+"="+binary.version)
		}
		for _, name := range wanted {
			if !outdated && !slices.ContainsFunc(selected, func(b availableBinary) bool { return b.name == name }) {
				systemutil.WriteLog(logPath, "##### SKIPPED: "+name+" is not available for "+arch+" in the source repository")
			}
		}
		if len(targets) == 0 {
			continue
		}
		if _, err := systemutil.CmdExecContext(a.ctx,
			fmt.Sprintf("cd %s && apt-get %s download %s", sq(a.downloads), a.archOpts(arch), quoteAll(targets)),
			fmt.Sprintf("Fetching the %s packages of %s", arch, source), logPath); err != nil {
			return err
		}
	}
	if len(fetched) == 0 {
		return fmt.Errorf("none of the binary packages (%s) is available", strings.Join(binaries, ", "))
	}
	return nil
}

func (a *aptSandbox) fetchedVersion(source string) (string, error) {
	files, err := filepath.Glob(filepath.Join(a.downloads, "*.dsc"))
	if err != nil {
		return "", err
	}
	for _, file := range files {
		name, version, err := dscIdentity(file)
		if err != nil {
			return "", err
		}
		if name == source {
			return version, nil
		}
	}
	return "", fmt.Errorf("the source package %s was not downloaded", source)
}

func (a *aptSandbox) publishedBinaries(source, arch string) []string {
	dist := irgshConfig.Repo.DistCodename + experimentalSuffix(a.submission.IsExperimental)
	return listedVersions(fmt.Sprintf("cd %s && reprepro -A %s -T deb --list-format '${package}\\n' listfilter %s %s",
		sq(filepath.Join(irgshConfig.Repo.Workdir, dist)), sq(arch), sq(dist),
		sq(fmt.Sprintf("$Source (== %s), Architecture (== %s)", source, arch))))
}

// injectImportedFiles hands the downloaded files to reprepro.
//
// An import replaces whatever version our repository carries, older or newer:
// the maintainer asked for that version. reprepro only ever upgrades on its
// own - it skips a package whose existing version is higher - so a differing
// version is removed first (see clearExistingVersions).
//
// reprepro is deliberately run without --nothingiserror: the exact version
// our repository already carries is reported and skipped, which is a
// successful no-op for an import rather than a failure.
func injectImportedFiles(logPath, workdir string, submission importSubmission, metadata map[string]sourceMeta, archs importArchitectures, debs []importedDeb) error {
	downloads := filepath.Join(workdir, "files")
	dist := irgshConfig.Repo.DistCodename + experimentalSuffix(submission.IsExperimental)
	distDir := filepath.Join(irgshConfig.Repo.Workdir, dist)

	gnupgDir := "GNUPGHOME=" + irgshConfig.Repo.GnupgDir
	if irgshConfig.IsDev {
		gnupgDir = ""
	}
	ignoreDistribution := ""
	if submission.IsExperimental {
		ignoreDistribution = "--ignore=wrongdistribution"
	}

	dscFiles, err := filepath.Glob(filepath.Join(downloads, "*.dsc"))
	if err != nil {
		return err
	}
	if len(dscFiles) == 0 && len(debs) == 0 {
		return fmt.Errorf("nothing was downloaded from the source repository")
	}
	systemutil.WriteLog(logPath, fmt.Sprintf("##### Importing %d source package(s) and %d binary package(s)",
		len(dscFiles), len(debs)))

	if err := clearExistingVersions(logPath, dist, distDir, gnupgDir, dscFiles, debs, archs.all(), submission.ForceVersion); err != nil {
		return err
	}

	if len(dscFiles) > 0 {
		systemutil.WriteLog(logPath, "##### Note: reprepro cannot check the .dsc signatures of an imported package, "+
			"because the uploaders' keys are not in the repository keyring. The download itself was already "+
			"verified against the source repository's signed Release file.")
	}

	for _, dsc := range dscFiles {
		meta := metadata[sourceNameOf(dsc)]
		if meta.section == "" {
			meta.section = "misc"
		}
		if meta.priority == "" {
			meta.priority = "optional"
		}

		cmdStr := fmt.Sprintf("mkdir -p %s && cd %s/ && %s reprepro -v -v -v %s --component %s --section %s --priority %s includedsc %s %s",
			sq(distDir), sq(distDir), gnupgDir, ignoreDistribution, submission.Component,
			sq(meta.section), sq(meta.priority), dist, sq(dsc))
		if _, err := systemutil.CmdExec(cmdStr, "Injecting the source package "+filepath.Base(dsc), logPath); err != nil {
			return err
		}
	}

	for _, deb := range debs {
		cmdStr := fmt.Sprintf("mkdir -p %s && cd %s/ && %s reprepro -v -v -v %s --component %s includedeb %s %s",
			sq(distDir), sq(distDir), gnupgDir, ignoreDistribution, submission.Component, dist, sq(deb.path))
		if _, err := systemutil.CmdExec(cmdStr, "Injecting the binary package "+filepath.Base(deb.path), logPath); err != nil {
			return err
		}
	}

	cmdStr := fmt.Sprintf("mkdir -p %s && cd %s/ && %s reprepro -v -v -v export", sq(distDir), sq(distDir), gnupgDir)
	_, err = systemutil.CmdExec(cmdStr, "Re-export and publish the reprepro repository", logPath)
	return err
}

// sourceNameOf derives the source package name from a .dsc filename, which
// is always "<source>_<version>.dsc".
func sourceNameOf(dscPath string) string {
	return strings.SplitN(filepath.Base(dscPath), "_", 2)[0]
}

// clearExistingVersions removes every package being imported whose version
// in our repository differs from the imported one, so that reprepro does not
// skip a downgrade with "as it has already <newer version>". The exact same
// version is left alone - reprepro skips it as a no-op - unless force is set,
// in which case it is removed and re-injected too.
//
// An architecture the import carries nothing for keeps its packages.
func clearExistingVersions(logPath, dist, distDir, gnupgDir string, dscFiles []string, debs []importedDeb, published []string, force bool) error {
	reprepro := func(args string) string {
		return fmt.Sprintf("mkdir -p %s && cd %s/ && %s reprepro %s", sq(distDir), sq(distDir), gnupgDir, args)
	}

	for _, dsc := range dscFiles {
		source, version, err := dscIdentity(dsc)
		if err != nil {
			return err
		}
		existing := listedVersions(reprepro(fmt.Sprintf("--list-format '${version}\\n' -T dsc list %s %s", dist, sq(source))))
		if needsReplacing(existing, version, force) {
			desc := fmt.Sprintf("Replacing the source of %s %s with the imported %s", source, strings.Join(existing, ", "), version)
			cmdStr := reprepro(fmt.Sprintf("-v -v -v -T dsc remove %s %s", dist, sq(source)))
			if _, err := systemutil.CmdExec(cmdStr, desc, logPath); err != nil {
				return fmt.Errorf("failed to remove the existing source of %s: %w", source, err)
			}
		}

		filter := fmt.Sprintf("$Source (== %s)", source)
		if !force {
			filter += fmt.Sprintf(", $SourceVersion (!= %s)", version)
		}
		for _, arch := range replacedArchitectures(debs, source, published) {
			cmdStr := reprepro(fmt.Sprintf("-v -v -v -A %s -T deb removefilter %s %s", sq(arch), dist, sq(filter)))
			desc := fmt.Sprintf("Removing the existing %s packages of %s", arch, source)
			if _, err := systemutil.CmdExec(cmdStr, desc, logPath); err != nil {
				return fmt.Errorf("failed to remove the existing %s packages of %s: %w", arch, source, err)
			}
		}
	}

	for _, deb := range debs {
		name, version, arch := deb.name, deb.version, deb.arch
		// An arch: all package is stored under every architecture, so it is
		// looked up across all of them; an architecture specific one only
		// replaces its own architecture.
		archFilter := ""
		if arch != "" && arch != "all" {
			archFilter = "-A " + sq(arch)
		}
		existing := listedVersions(reprepro(fmt.Sprintf("--list-format '${version}\\n' -T deb %s list %s %s", archFilter, dist, sq(name))))
		if !needsReplacing(existing, version, force) {
			continue
		}
		cmdStr := reprepro(fmt.Sprintf("-v -v -v -T deb %s remove %s %s", archFilter, dist, sq(name)))
		desc := fmt.Sprintf("Replacing %s %s with the imported %s", name, strings.Join(existing, ", "), version)
		if _, err := systemutil.CmdExec(cmdStr, desc, logPath); err != nil {
			return fmt.Errorf("failed to remove the existing %s: %w", name, err)
		}
	}
	return nil
}

// needsReplacing reports whether a package listed in our repository at
// existing versions has to be removed before version can be injected.
func needsReplacing(existing []string, version string, force bool) bool {
	for _, v := range existing {
		if force || v != version {
			return true
		}
	}
	return false
}

// listedVersions runs a reprepro list and returns the distinct versions it
// printed. A repository that has no database yet has nothing to replace, so a
// failing list is taken as an empty one.
func listedVersions(cmdStr string) []string {
	out, err := systemutil.CmdExec(cmdStr+" 2>/dev/null", "", "")
	if err != nil {
		return nil
	}
	return uniqueLines(out)
}

func uniqueLines(out string) []string {
	var lines []string
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || seen[line] {
			continue
		}
		seen[line] = true
		lines = append(lines, line)
	}
	return lines
}

// dscIdentity reads the source name and full version (epoch included, which
// the filename leaves out) from a .dsc file.
func dscIdentity(dscFile string) (source, version string, err error) {
	content, err := os.ReadFile(dscFile)
	if err != nil {
		return "", "", err
	}
	fields := controlFields(string(content))
	source, version = fields["Source"], fields["Version"]
	if source == "" || version == "" {
		return "", "", fmt.Errorf("%s carries no source name or version", filepath.Base(dscFile))
	}
	return source, version, nil
}

// debIdentity reads the package name, version and architecture of a .deb.
func debIdentity(debFile string) (name, version, arch string, err error) {
	out, err := systemutil.CmdExec("dpkg-deb --field "+sq(debFile)+" Package Version Architecture", "", "")
	if err != nil {
		return "", "", "", fmt.Errorf("failed to read the control fields of %s: %w", filepath.Base(debFile), err)
	}
	fields := controlFields(out)
	name, version, arch = fields["Package"], fields["Version"], fields["Architecture"]
	if name == "" || version == "" {
		return "", "", "", fmt.Errorf("%s carries no package name or version", filepath.Base(debFile))
	}
	return name, version, arch, nil
}

// controlFields parses the single-line fields of a Debian control paragraph,
// keeping the first occurrence of each. The PGP armour around a signed .dsc
// is skipped naturally: none of its lines look like "Field: value" with a
// field of interest.
func controlFields(content string) map[string]string {
	fields := map[string]string{}
	for _, line := range strings.Split(content, "\n") {
		if line == "" || line[0] == ' ' || line[0] == '\t' {
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		if _, dup := fields[key]; !dup {
			fields[key] = strings.TrimSpace(value)
		}
	}
	return fields
}

// lastLine returns the last non-empty line of a command output.
func lastLine(out string) string {
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			return lines[i]
		}
	}
	return ""
}

// sq shell-quotes a string.
func sq(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

// errRepoNotExported reports that the distribution has never been published,
// so there is nothing to resolve the imported packages against.
var errRepoNotExported = errors.New("the distribution has not been exported yet")

// targetSandbox models the machine a user installs on: our own repository
// plus the upstream distribution it sits on top of.
//
// Importing from a newer suite is the whole point of an import job, and it is
// also how a repository ends up with a package nobody can install: sid's
// firefox wants a libc6 that our base does not have. Resolving the imported
// packages against that pair before injecting them catches it while the
// repository is still clean.
type targetSandbox struct {
	ctx  context.Context
	root string
	// downloads is where the fetched packages are, indexed as a repository of
	// their own so each can be tested without installing all of them.
	downloads  string
	submission importSubmission
	archs      importArchitectures
	arch       string
}

func newTargetSandbox(ctx context.Context, workdir string, submission importSubmission, archs importArchitectures, arch string) *targetSandbox {
	return &targetSandbox{
		ctx:        ctx,
		root:       filepath.Join(workdir, "apt-target-"+arch),
		downloads:  filepath.Join(workdir, "files"),
		submission: submission,
		archs:      archs,
		arch:       arch,
	}
}

func (t *targetSandbox) aptOpts() string {
	if slices.Contains(t.archs.partial, t.arch) {
		return aptOptsFor(t.root, true, t.archs.primary, t.arch)
	}
	return aptOptsFor(t.root, true, t.arch)
}

// upstreamComponents turns the reprepro update syntax used in the repo config
// ("main non-free>restricted contrib>extras") into plain component names.
func upstreamComponents(configured string) string {
	var components []string
	for _, field := range strings.Fields(configured) {
		components = append(components, strings.SplitN(field, ">", 2)[0])
	}
	if len(components) == 0 {
		return "main"
	}
	return strings.Join(components, " ")
}

// exportedRepoDir is where reprepro publishes a distribution, and so what a
// user's machine actually installs from.
func exportedRepoDir(dist string) string {
	return filepath.Join(irgshConfig.Repo.Workdir, dist, "www")
}

func (t *targetSandbox) prepare(logPath string, debs []importedDeb) error {
	if _, err := prepareAptRoot(t.root, t.submission.KeyringPath); err != nil {
		return err
	}

	dist := irgshConfig.Repo.DistCodename + experimentalSuffix(t.submission.IsExperimental)
	ourRepo := exportedRepoDir(dist)

	// The check resolves against our own distribution and nothing else.
	//
	// It is tempting to add the configured upstream as a second source, but
	// the repository merges upstream into itself (reprepro Update), so what
	// users can install is whatever we have published. Adding the live
	// upstream would satisfy dependencies from the very suite the packages
	// are being imported from, which is precisely the mistake this check
	// exists to catch.
	if _, err := os.Stat(filepath.Join(ourRepo, "dists", dist, "Release")); err != nil {
		return errRepoNotExported
	}

	components := irgshConfig.Repo.DistComponents
	if components == "" {
		components = t.submission.Component
	}
	sourcesList := fmt.Sprintf("deb [trusted=yes] file://%s %s %s\n", ourRepo, dist, components)

	// The downloaded packages are indexed as a repository of their own rather
	// than being passed to apt as files. A file on the apt command line is a
	// package to install; in an index it is merely available, which is what
	// lets each package be tested on its own while its siblings stay
	// resolvable.
	if err := t.indexDownloads(logPath); err != nil {
		return err
	}
	sourcesList += fmt.Sprintf("deb [trusted=yes] file://%s ./\n", t.downloads)

	if err := t.pinDownloads(logPath, debs); err != nil {
		return err
	}

	if err := os.WriteFile(filepath.Join(t.root, "sources.list"), []byte(sourcesList), 0644); err != nil {
		return fmt.Errorf("failed to write the target sources list: %w", err)
	}
	systemutil.WriteLog(logPath, "##### Checking against\n"+sourcesList)

	_, err := systemutil.CmdExecContext(
		t.ctx,
		fmt.Sprintf("apt-get %s update", t.aptOpts()),
		"Fetching the package indices of the target repository",
		logPath,
	)
	return err
}

// pinDownloads makes every downloaded version the candidate for its package,
// so the check sees the repository as it will be once the import is in: an
// imported package replaces what our repository carries, older or newer (see
// clearExistingVersions).
//
// Without it apt prefers the higher version, and importing an older
// libreoffice failed on python3-uno wanting libreoffice-core (= 4:25...)
// while apt insisted on the 4:26 copy already in the repository - the very
// copy the import removes. Nothing is installed in the sandbox, so 990 is
// enough to win over the default 500 without having to allow downgrades.
func (t *targetSandbox) pinDownloads(logPath string, debs []importedDeb) error {
	var stanzas []string
	for _, deb := range debs {
		stanzas = append(stanzas, pinStanza(deb.name, deb.version))
	}
	if err := os.WriteFile(filepath.Join(t.root, "preferences"), []byte(strings.Join(stanzas, "\n")), 0644); err != nil {
		return fmt.Errorf("failed to write the target preferences: %w", err)
	}
	systemutil.WriteLog(logPath, fmt.Sprintf("##### Preferring the %d imported package version(s) over the repository's own", len(stanzas)))
	return nil
}

func pinStanza(name, version string) string {
	return fmt.Sprintf("Package: %s\nPin: version %s\nPin-Priority: 990\n", name, version)
}

// indexDownloads writes a Packages index over the downloaded .deb files so
// apt can resolve them by name.
//
// apt-ftparchive (apt-utils) and dpkg-scanpackages (dpkg-dev) do the same job;
// whichever the worker has is used.
func (t *targetSandbox) indexDownloads(logPath string) error {
	_, err := systemutil.CmdExecContext(
		t.ctx,
		fmt.Sprintf("cd %s && { apt-ftparchive packages . > Packages || dpkg-scanpackages --multiversion . > Packages; }",
			sq(t.downloads)),
		"Indexing the downloaded packages",
		logPath,
	)
	if err != nil {
		return fmt.Errorf("failed to index the downloaded packages: %w", err)
	}
	return nil
}

// simulate asks apt to resolve the downloaded packages against the target,
// exactly as it would on a user's machine.
//
// Each package is resolved on its own. Asking apt for all of them at once
// answers a different question - whether they are co-installable - which a
// repository never requires: strongswan-charon and charon-systemd declare
// Conflicts on each other, and both still belong in the archive. The other
// downloaded files are still on the apt command line as local candidates, so
// a package may satisfy its dependencies from its own siblings.
func (t *targetSandbox) simulate(logPath string, debs []importedDeb) error {
	var failed []string
	for _, deb := range debs {
		// The exact version is asked for: by name alone apt would pick the
		// newer copy our repository already carries, and a downgrade would
		// go unchecked.
		name := deb.name
		if deb.arch != "all" {
			name += ":" + deb.arch
		}
		_, err := systemutil.CmdExecContext(
			t.ctx,
			fmt.Sprintf("apt-get %s --simulate --no-install-recommends install %s", t.aptOpts(), sq(name+"="+deb.version)),
			"Simulating the installation of "+name,
			logPath,
		)
		if err != nil {
			failed = append(failed, name)
		}
	}

	if len(failed) > 0 {
		return fmt.Errorf("not installable on top of the repository: %s", strings.Join(failed, ", "))
	}
	return nil
}

// checkDependencies reports whether the imported packages are installable on
// a machine that has our repository and its upstream distribution.
func checkDependencies(ctx context.Context, logPath, workdir string, submission importSubmission, archs importArchitectures, arch string, debs, checked []importedDeb) error {
	target := newTargetSandbox(ctx, workdir, submission, archs, arch)
	if err := target.prepare(logPath, debs); err != nil {
		if errors.Is(err, errRepoNotExported) {
			// Nothing has been published yet, so there is nothing to resolve
			// against. Say so rather than reporting a pass.
			systemutil.WriteLog(logPath, "##### Skipping the dependency check: "+
				irgshConfig.Repo.DistCodename+experimentalSuffix(submission.IsExperimental)+
				" has not been exported yet, so there is nothing to check the packages against")
			return nil
		}
		return fmt.Errorf("could not prepare the dependency check: %w", err)
	}
	return target.simulate(logPath, checked)
}
