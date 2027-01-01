package usecase

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/blankon/irgsh-go/internal/chief/domain"
	"github.com/blankon/irgsh-go/internal/monitoring"
	"github.com/blankon/irgsh-go/pkg/httputil"
	"github.com/blankon/irgsh-go/pkg/systemutil"
)

// safeKeyringPath matches an absolute path to a keyring file, with no shell
// metacharacters: the worker interpolates it into a command.
var safeKeyringPath = regexp.MustCompile(`^[a-zA-Z0-9._/-]+\.(gpg|asc)$`)

// SubmissionService handles package submission, retry, ISO build and package
// import workflows.
type SubmissionService struct {
	taskQueue   TaskQueue
	storage     FileStorage
	gpg         GPGVerifier
	jobStore    JobStore
	isoStore    ISOJobStore
	importStore ImportJobStore
	workers     InstanceRegistry
}

func NewSubmissionService(
	taskQueue TaskQueue,
	storage FileStorage,
	gpg GPGVerifier,
	jobStore JobStore,
	isoStore ISOJobStore,
	importStore ImportJobStore,
	workers InstanceRegistry,
) *SubmissionService {
	return &SubmissionService{
		taskQueue:   taskQueue,
		storage:     storage,
		gpg:         gpg,
		jobStore:    jobStore,
		isoStore:    isoStore,
		importStore: importStore,
		workers:     workers,
	}
}

func (ss *SubmissionService) SubmitPackage(submission domain.Submission) (domain.SubmitPayloadResponse, error) {
	if submission.Dist == "" {
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusBadRequest, "dist is required")
	}
	if !domain.SafeIDPattern.MatchString(submission.Dist) {
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusBadRequest, "dist contains unsupported characters")
	}
	if !domain.SafeIDPattern.MatchString(submission.MaintainerFingerprint) {
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusBadRequest, "invalid maintainer fingerprint")
	}
	if !domain.SafeIDPattern.MatchString(submission.PackageName) {
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusBadRequest, "invalid package name")
	}
	if !domain.SafeIDPattern.MatchString(submission.Tarball) {
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusBadRequest, "invalid tarball identifier")
	}
	configured := ss.buildArchitectures(submission.Dist)
	requested, err := requestedArchitectures(submission.Dist, submission.Architectures, configured)
	if err != nil {
		return domain.SubmitPayloadResponse{}, err
	}
	if err := ss.requireAnyBuilder(submission.Dist, requested); err != nil {
		return domain.SubmitPayloadResponse{}, err
	}

	submission.Architectures = nil
	submission.Timestamp = time.Now()
	submission.TaskUUID = packageTaskUUID(submission.Timestamp, submission.MaintainerFingerprint, submission.PackageName)

	if err := ss.storage.EnsureDir(filepath.Join(ss.storage.SubmissionsDir(), submission.TaskUUID)); err != nil {
		log.Println(err)
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusInternalServerError, "500")
	}

	src := filepath.Join(ss.storage.SubmissionsDir(), submission.Tarball+".tar.gz")
	path := ss.storage.SubmissionTarballPath(submission.TaskUUID)
	if err := systemutil.MoveFile(src, path); err != nil {
		log.Println(err)
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusInternalServerError, "500")
	}

	if err := ss.storage.ExtractSubmission(submission.TaskUUID); err != nil {
		log.Println(err)
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusInternalServerError, "500")
	}

	src = filepath.Join(ss.storage.SubmissionsDir(), submission.Tarball+".token")
	path = ss.storage.SubmissionSignaturePath(submission.TaskUUID)
	if err := systemutil.MoveFile(src, path); err != nil {
		log.Println(err)
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusInternalServerError, "500")
	}

	if err := ss.gpg.VerifySignedSubmission(ss.storage.SubmissionDirPath(submission.TaskUUID)); err != nil {
		log.Println(err)
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusUnauthorized, "401 Unauthorized")
	}

	targets, err := ss.buildTargets(submission.TaskUUID, configured, requested)
	if err != nil {
		return domain.SubmitPayloadResponse{}, err
	}
	if err := requireOnlineWorkers(ss.workers, submission.Dist, packageWorkers(targets[0].Arch)); err != nil {
		return domain.SubmitPayloadResponse{}, err
	}

	response := domain.SubmitPayloadResponse{PipelineID: submission.TaskUUID}
	for i, target := range targets {
		job := submission
		job.Arch, job.ArchOnly, job.SharedOnly = target.Arch, target.ArchOnly, target.SharedOnly
		if i == 0 {
			if err := ss.queueBuild(job); err != nil {
				return domain.SubmitPayloadResponse{}, err
			}
			ss.recordPackageJob(job, submission.TaskUUID, "PENDING")
			response.Builds = append(response.Builds, domain.PackageBuild{PipelineID: job.TaskUUID, Arch: job.Arch, State: "PENDING"})
			continue
		}

		job.TaskUUID = packageTaskUUID(job.Timestamp, job.MaintainerFingerprint, job.PackageName)
		build := domain.PackageBuild{PipelineID: job.TaskUUID, Arch: job.Arch, State: "PENDING"}
		if err := ss.queueSibling(job, submission.TaskUUID); err != nil {
			log.Printf("The %s build of %s was not queued: %v\n", job.Arch, submission.TaskUUID, err)
			build.State, build.Error = domain.StateFailed, errorMessage(err)
		}
		ss.recordPackageJob(job, submission.TaskUUID, build.State)
		response.Builds = append(response.Builds, build)
	}
	return response, nil
}

func (ss *SubmissionService) RetryPipeline(oldTaskUUID, arch string) (domain.SubmitPayloadResponse, error) {
	if !domain.SafeIDPattern.MatchString(oldTaskUUID) {
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusBadRequest, "invalid pipeline identifier")
	}
	if ss.jobStore == nil {
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusServiceUnavailable, `{"error": "monitoring is not enabled, retry requires job tracking"}`)
	}

	job, err := ss.jobStore.GetJob(oldTaskUUID)
	if err != nil {
		log.Printf("Job not found for retry: %s: %v\n", oldTaskUUID, err)
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusNotFound, `{"error": "job not found"}`)
	}
	job, arch, err = ss.retryTarget(job, arch)
	if err != nil {
		return domain.SubmitPayloadResponse{}, err
	}
	oldTaskUUID = job.TaskUUID
	if err := requireOnlineWorkers(ss.workers, job.Dist, packageWorkers(arch)); err != nil {
		return domain.SubmitPayloadResponse{}, err
	}

	parts := strings.Split(oldTaskUUID, "_")
	var maintainerFingerprint string
	if len(parts) >= 3 {
		maintainerFingerprint = parts[2]
	}

	newTimestamp := time.Now()
	newTaskUUID := packageTaskUUID(newTimestamp, maintainerFingerprint, job.PackageName)

	submissionsDir := ss.storage.SubmissionsDir()
	oldTarball := filepath.Join(submissionsDir, oldTaskUUID+".tar.gz")
	newTarball := filepath.Join(submissionsDir, newTaskUUID+".tar.gz")
	oldDir := filepath.Join(submissionsDir, oldTaskUUID)
	newDir := filepath.Join(submissionsDir, newTaskUUID)

	log.Printf("Retry: copying submission files from %s to %s\n", oldTaskUUID, newTaskUUID)

	if _, err := os.Stat(oldTarball); os.IsNotExist(err) {
		log.Printf("Original submission tarball not found: %s\n", oldTarball)
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusNotFound, `{"error": "original submission tarball not found, cannot retry"}`)
	}

	if err := ss.storage.CopyFileWithSudo(oldTarball, newTarball); err != nil {
		log.Printf("Failed to copy submission tarball: %v\n", err)
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusInternalServerError, `{"error": "failed to copy submission files for retry"}`)
	}

	if _, err := os.Stat(oldDir); err == nil {
		if err := ss.storage.CopyDirWithSudo(oldDir, newDir); err != nil {
			log.Printf("Failed to copy submission directory: %v\n", err)
			return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusInternalServerError, `{"error": "failed to copy submission directory for retry"}`)
		}
		if err := ss.storage.ChownRecursiveWithSudo(newDir); err != nil {
			log.Printf("Failed to chown submission directory: %v\n", err)
		}
	}

	if err := ss.storage.ChownWithSudo(newTarball); err != nil {
		log.Printf("Failed to chown tarball: %v\n", err)
	}

	archOnly, err := ss.retryArchOnly(newTaskUUID, job.Dist, arch)
	if err != nil {
		return domain.SubmitPayloadResponse{}, err
	}

	log.Printf("Retry: submission files copied successfully\n")

	submission := domain.Submission{
		TaskUUID:              newTaskUUID,
		Timestamp:             newTimestamp,
		Dist:                  job.Dist,
		Arch:                  arch,
		ArchOnly:              archOnly,
		PackageName:           job.PackageName,
		PackageVersion:        job.PackageVersion,
		PackageURL:            job.PackageURL,
		SourceURL:             job.SourceURL,
		Maintainer:            job.Maintainer,
		MaintainerFingerprint: maintainerFingerprint,
		Component:             job.Component,
		IsExperimental:        job.IsExperimental,
		ForceVersion:          job.ForceVersion,
		SharedOnly:            job.SharedOnly && arch == jobArch(job),
		PackageBranch:         job.PackageBranch,
		SourceBranch:          job.SourceBranch,
	}

	if err := ss.queueBuild(submission); err != nil {
		return domain.SubmitPayloadResponse{}, err
	}
	ss.recordPackageJob(submission, submissionIDOf(job), "PENDING")

	log.Printf("Job %s retried as new pipeline %s\n", oldTaskUUID, newTaskUUID)

	return domain.SubmitPayloadResponse{
		PipelineID: newTaskUUID,
		Builds:     []domain.PackageBuild{{PipelineID: newTaskUUID, Arch: arch, State: "PENDING"}},
	}, nil
}

func (ss *SubmissionService) BuildISO(submission domain.ISOSubmission) (domain.SubmitPayloadResponse, error) {
	if submission.Dist == "" {
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusBadRequest, "dist is required")
	}
	if !domain.SafeIDPattern.MatchString(submission.Dist) {
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusBadRequest, "dist contains unsupported characters")
	}
	if submission.Branch == "" {
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusBadRequest, "branch is required")
	}
	if err := requireOnlineWorkers(ss.workers, submission.Dist, isoWorkers); err != nil {
		return domain.SubmitPayloadResponse{}, err
	}

	submission.Timestamp = time.Now()
	submission.TaskUUID = submission.Timestamp.Format("2006-01-02-150405") + "_" + uuid.New().String() + "_iso"

	jsonStr, err := json.Marshal(submission)
	if err != nil {
		log.Println(err.Error())
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusBadRequest, "400")
	}

	if err := ss.taskQueue.SendISOTask(submission.TaskUUID, submission.Dist, jsonStr); err != nil {
		log.Printf("Could not send ISO task: %v\n", err)
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusInternalServerError, "500")
	}

	if ss.isoStore != nil {
		isoJob := monitoring.ISOJobInfo{
			TaskUUID: submission.TaskUUID,
			Dist:     submission.Dist,
			// RepoURL is left empty: the live-build repository is the ISO
			// worker's own config now, so chief never learns it. The column
			// stays for existing databases.
			Branch:      submission.Branch,
			SubmittedAt: submission.Timestamp,
			State:       "PENDING",
		}
		if err := ss.isoStore.RecordISOJob(isoJob); err != nil {
			log.Printf("Failed to record ISO job: %v\n", err)
		}
	}

	return domain.SubmitPayloadResponse{PipelineID: submission.TaskUUID}, nil
}

// ImportPackages queues a job that pulls already built packages out of an
// external Debian repository and injects them into ours.
func (ss *SubmissionService) ImportPackages(submission domain.ImportSubmission) (domain.SubmitPayloadResponse, error) {
	// An irgsh-cli older than 2.2.0 sends the two distributions the other way
	// round; fold it into the current shape before anything reads them.
	submission.Normalize()

	if submission.SourceURL == "" {
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusBadRequest, "sourceUrl is required")
	}
	if _, err := url.ParseRequestURI(submission.SourceURL); err != nil {
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusBadRequest, "sourceUrl is not a valid URL")
	}
	if submission.Dist == "" {
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusBadRequest, "dist is required")
	}
	if !domain.SafeIDPattern.MatchString(submission.Dist) {
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusBadRequest, "dist contains unsupported characters")
	}
	if submission.SourceDist == "" {
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusBadRequest, "sourceDist is required")
	}
	if !domain.SafeIDPattern.MatchString(submission.SourceDist) {
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusBadRequest, "sourceDist contains unsupported characters")
	}
	if len(submission.PackageNames) == 0 {
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusBadRequest, "packageNames is required")
	}

	// Everything below is interpolated into shell commands on the worker.
	for _, name := range submission.PackageNames {
		if !domain.SafeDebianNamePattern.MatchString(name) {
			return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusBadRequest,
				fmt.Sprintf("invalid package name: %q", name))
		}
	}
	if submission.SourceComponent == "" {
		submission.SourceComponent = "main"
	}
	if submission.Component == "" {
		submission.Component = "main"
	}
	for _, component := range []string{submission.SourceComponent, submission.Component} {
		if !domain.SafeIDPattern.MatchString(component) {
			return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusBadRequest,
				fmt.Sprintf("invalid component: %q", component))
		}
	}

	if submission.KeyringPath != "" {
		if !filepath.IsAbs(submission.KeyringPath) || !safeKeyringPath.MatchString(submission.KeyringPath) {
			return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusBadRequest,
				"keyringPath must be an absolute path to a .gpg or .asc keyring on the repo worker")
		}
	}
	if err := requireOnlineWorkers(ss.workers, submission.Dist, importWorkers); err != nil {
		return domain.SubmitPayloadResponse{}, err
	}

	submission.Timestamp = time.Now()
	submission.TaskUUID = submission.Timestamp.Format("2006-01-02-150405") + "_" + uuid.New().String() + "_import"

	jsonStr, err := json.Marshal(submission)
	if err != nil {
		log.Println(err.Error())
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusBadRequest, "400")
	}

	if err := ss.taskQueue.SendImportTask(submission.TaskUUID, submission.Dist, jsonStr); err != nil {
		log.Printf("Could not send import task: %v\n", err)
		return domain.SubmitPayloadResponse{}, httputil.NewHTTPError(http.StatusInternalServerError, "500")
	}

	if ss.importStore != nil {
		// The stored columns keep the meaning they were created with - dist
		// is the suite imported from, target_dist ours - so that rows written
		// before the fields were swapped still read correctly.
		importJob := monitoring.ImportJobInfo{
			TaskUUID:       submission.TaskUUID,
			SourceURL:      submission.SourceURL,
			Dist:           submission.SourceDist,
			TargetDist:     submission.Dist,
			Packages:       strings.Join(submission.PackageNames, ", "),
			Component:      submission.Component,
			Maintainer:     submission.Maintainer,
			IsExperimental: submission.IsExperimental,
			SubmittedAt:    submission.Timestamp,
			State:          "PENDING",
		}
		if err := ss.importStore.RecordImportJob(importJob); err != nil {
			log.Printf("Failed to record import job: %v\n", err)
		}
	}

	return domain.SubmitPayloadResponse{PipelineID: submission.TaskUUID}, nil
}
