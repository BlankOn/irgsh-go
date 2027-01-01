package usecase

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/blankon/irgsh-go/internal/chief/domain"
	"github.com/blankon/irgsh-go/internal/config"
	"github.com/blankon/irgsh-go/internal/monitoring"
	"github.com/blankon/irgsh-go/pkg/httputil"
)

type buildTarget struct {
	Arch       string
	ArchOnly   bool
	SharedOnly bool
}

func packageTaskUUID(at time.Time, fingerprint, packageName string) string {
	return at.Format("2006-01-02-150405") + "_" + uuid.New().String() + "_" + fingerprint + "_" + packageName
}

func submissionIDOf(job *monitoring.JobInfo) string {
	if job.SubmissionID != "" {
		return job.SubmissionID
	}
	return job.TaskUUID
}

func jobArch(job *monitoring.JobInfo) string {
	if job.Arch != "" {
		return job.Arch
	}
	return config.DefaultArch
}

func errorMessage(err error) string {
	var httpErr httputil.HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.Message
	}
	return err.Error()
}

func (ss *SubmissionService) buildArchitectures(dist string) []string {
	if ss.workers != nil {
		instances, err := ss.workers.ListInstances(monitoring.InstanceTypeRepo, monitoring.StatusOnline)
		if err != nil {
			log.Printf("Could not read the build architectures of %s: %v\n", dist, err)
		}
		for _, inst := range instances {
			if archs := strings.Fields(inst.BuildArchitectures); inst.Dist == dist && len(archs) > 0 {
				return archs
			}
		}
	}
	return []string{config.DefaultArch}
}

func requestedArchitectures(dist string, requested, configured []string) ([]string, error) {
	if len(requested) == 0 {
		return configured, nil
	}
	for _, arch := range requested {
		if !slices.Contains(configured, arch) {
			return nil, httputil.NewHTTPError(http.StatusUnprocessableEntity, fmt.Sprintf(
				"architecture %q is not built for dist '%s' (built architectures: %s)", arch, dist, strings.Join(configured, ", ")))
		}
	}
	return requested, nil
}

func (ss *SubmissionService) requireAnyBuilder(dist string, archs []string) error {
	var first error
	for _, arch := range archs {
		err := requireOnlineWorkers(ss.workers, dist, packageWorkers(arch))
		if err == nil {
			return nil
		}
		if first == nil {
			first = err
		}
	}
	return first
}

func (ss *SubmissionService) buildTargets(taskUUID string, configured, requested []string) ([]buildTarget, error) {
	if len(configured) == 1 && configured[0] == config.DefaultArch {
		return []buildTarget{{Arch: config.DefaultArch}}, nil
	}
	supported, err := sourceArchitectures(ss.storage.SubmissionDirPath(taskUUID))
	if err != nil {
		log.Printf("Could not read the architectures of %s: %v\n", taskUUID, err)
		return nil, httputil.NewHTTPError(http.StatusBadRequest, "the signed source package does not state its architectures")
	}
	var targets []buildTarget
	for _, target := range selectTargets(supported, configured) {
		if slices.Contains(requested, target.Arch) {
			targets = append(targets, target)
		}
	}
	if len(targets) == 0 {
		return nil, httputil.NewHTTPError(http.StatusUnprocessableEntity, fmt.Sprintf(
			"the package supports %q, so there is nothing to build for %s", strings.Join(supported, " "), strings.Join(requested, ", ")))
	}
	return targets, nil
}

func selectTargets(supported, configured []string) []buildTarget {
	ordered := slices.Clone(configured)
	slices.SortStableFunc(ordered, func(a, b string) int {
		switch {
		case a == b:
			return 0
		case a == config.DefaultArch:
			return -1
		case b == config.DefaultArch:
			return 1
		}
		return 0
	})
	ordered = slices.Compact(ordered)

	var targets []buildTarget
	for _, arch := range ordered {
		if slices.ContainsFunc(supported, func(pattern string) bool { return matchesArchitecture(pattern, arch) }) {
			targets = append(targets, buildTarget{Arch: arch, ArchOnly: len(targets) > 0})
		}
	}
	if len(targets) == 0 && slices.Contains(supported, "all") {
		return []buildTarget{{Arch: ordered[0], SharedOnly: true}}
	}
	return targets
}

func matchesArchitecture(pattern, arch string) bool {
	if pattern == "any" || pattern == arch {
		return true
	}
	parts := strings.Split(pattern, "-")
	if len(parts) < 2 || len(parts) > 3 {
		return false
	}
	matches := func(part, value string) bool { return part == "any" || part == value }
	if len(parts) == 3 && !matches(parts[0], "gnu") {
		return false
	}
	return matches(parts[len(parts)-2], "linux") && matches(parts[len(parts)-1], arch)
}

func sourceArchitectures(submissionDir string) ([]string, error) {
	files, err := filepath.Glob(filepath.Join(submissionDir, "signed", "*.dsc"))
	if err != nil {
		return nil, err
	}
	if len(files) != 1 {
		return nil, fmt.Errorf("expected exactly one signed .dsc, found %d", len(files))
	}
	content, err := os.ReadFile(files[0])
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(content), "\n") {
		if value, ok := strings.CutPrefix(line, "Architecture:"); ok {
			if archs := strings.Fields(value); len(archs) > 0 {
				return archs, nil
			}
		}
	}
	return nil, fmt.Errorf("%s has no Architecture field", filepath.Base(files[0]))
}

func (ss *SubmissionService) queueBuild(submission domain.Submission) error {
	payload, err := json.Marshal(submission)
	if err != nil {
		log.Println(err)
		return httputil.NewHTTPError(http.StatusInternalServerError, "failed to prepare the build task")
	}
	if err := ss.taskQueue.SendBuildChain(submission.TaskUUID, submission.Dist, submission.Arch, payload); err != nil {
		log.Printf("Could not send build chain: %v\n", err)
		return httputil.NewHTTPError(http.StatusInternalServerError, "failed to queue the build task")
	}
	return nil
}

func (ss *SubmissionService) queueSibling(submission domain.Submission, primaryUUID string) error {
	if err := os.Link(ss.storage.SubmissionTarballPath(primaryUUID), ss.storage.SubmissionTarballPath(submission.TaskUUID)); err != nil {
		log.Println(err)
		return httputil.NewHTTPError(http.StatusInternalServerError, "failed to prepare the submission files")
	}
	if err := requireOnlineWorkers(ss.workers, submission.Dist, packageWorkers(submission.Arch)); err != nil {
		return err
	}
	return ss.queueBuild(submission)
}

func (ss *SubmissionService) recordPackageJob(submission domain.Submission, submissionID, state string) {
	if ss.jobStore == nil {
		return
	}
	err := ss.jobStore.RecordJob(monitoring.JobInfo{
		TaskUUID:       submission.TaskUUID,
		SubmissionID:   submissionID,
		Dist:           submission.Dist,
		Arch:           submission.Arch,
		PackageName:    submission.PackageName,
		PackageVersion: submission.PackageVersion,
		Maintainer:     submission.Maintainer,
		Component:      submission.Component,
		IsExperimental: submission.IsExperimental,
		ForceVersion:   submission.ForceVersion,
		SharedOnly:     submission.SharedOnly,
		SubmittedAt:    submission.Timestamp,
		State:          state,
		PackageURL:     submission.PackageURL,
		SourceURL:      submission.SourceURL,
		PackageBranch:  submission.PackageBranch,
		SourceBranch:   submission.SourceBranch,
	})
	if err != nil {
		log.Printf("Failed to record job: %v\n", err)
	}
}

func (ss *SubmissionService) retryTarget(job *monitoring.JobInfo, arch string) (*monitoring.JobInfo, string, error) {
	if arch == "" || arch == jobArch(job) {
		return job, jobArch(job), nil
	}
	if _, err := requestedArchitectures(job.Dist, []string{arch}, ss.buildArchitectures(job.Dist)); err != nil {
		return nil, "", err
	}
	siblings, err := ss.jobStore.GetSubmissionJobs(submissionIDOf(job))
	if err != nil {
		log.Printf("Failed to list the jobs of %s: %v\n", submissionIDOf(job), err)
		return nil, "", httputil.NewHTTPError(http.StatusInternalServerError, "failed to list the jobs of this submission")
	}
	for _, sibling := range slices.Backward(siblings) {
		if jobArch(sibling) == arch {
			return sibling, arch, nil
		}
	}
	return job, arch, nil
}

func (ss *SubmissionService) retryArchOnly(taskUUID, dist, arch string) (bool, error) {
	if arch == config.DefaultArch {
		return false, nil
	}
	dir := ss.storage.SubmissionDirPath(taskUUID)
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		if err := ss.storage.EnsureDir(dir); err != nil {
			log.Println(err)
			return false, httputil.NewHTTPError(http.StatusInternalServerError, "failed to prepare the submission files")
		}
		if err := ss.storage.ExtractSubmission(taskUUID); err != nil {
			log.Println(err)
			return false, httputil.NewHTTPError(http.StatusInternalServerError, "failed to extract the submission files")
		}
	}
	configured := ss.buildArchitectures(dist)
	if !slices.Contains(configured, arch) {
		configured = append(slices.Clone(configured), arch)
	}
	targets, err := ss.buildTargets(taskUUID, configured, []string{arch})
	if err != nil {
		return false, err
	}
	return targets[0].ArchOnly, nil
}

func latestPerArchitecture(jobs []*monitoring.JobInfo) []*monitoring.JobInfo {
	var latest []*monitoring.JobInfo
	for _, job := range jobs {
		i := slices.IndexFunc(latest, func(other *monitoring.JobInfo) bool { return jobArch(other) == jobArch(job) })
		if i < 0 {
			latest = append(latest, job)
		} else {
			latest[i] = job
		}
	}
	return latest
}
