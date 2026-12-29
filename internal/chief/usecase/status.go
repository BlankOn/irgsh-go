package usecase

import (
	"log"

	"github.com/blankon/irgsh-go/internal/chief/domain"
	"github.com/blankon/irgsh-go/internal/monitoring"
)

// StatusService handles build and ISO status queries.
type StatusService struct {
	taskQueue TaskQueue
	cancels   *CancelService
	jobStore  JobStore
}

func NewStatusService(taskQueue TaskQueue, cancels *CancelService, jobStore JobStore) *StatusService {
	return &StatusService{taskQueue: taskQueue, cancels: cancels, jobStore: jobStore}
}

// pipelineState reports the state a client should see. A cancelled job is
// reported as such rather than as the FAILURE machinery records once the
// worker abandons it.
func (st *StatusService) pipelineState(UUID, derived string) string {
	if st.cancels.IsCanceled(UUID) {
		return domain.StateCanceled
	}
	return derived
}

func (st *StatusService) BuildStatus(UUID string) (domain.BuildStatusResponse, error) {
	var job *monitoring.JobInfo
	if st.jobStore != nil {
		job, _ = st.jobStore.GetJob(UUID)
	}
	build := st.packageBuild(UUID, job)
	response := domain.BuildStatusResponse{
		PipelineID:  UUID,
		JobStatus:   build.State,
		BuildStatus: build.BuildStatus,
		RepoStatus:  build.RepoStatus,
		State:       build.State,
	}
	if job == nil {
		return response, nil
	}

	jobs, err := st.jobStore.GetSubmissionJobs(submissionIDOf(job))
	if err != nil {
		log.Printf("Failed to list the jobs of %s: %v\n", submissionIDOf(job), err)
		return response, nil
	}
	for _, sibling := range latestPerArchitecture(jobs) {
		response.Builds = append(response.Builds, st.packageBuild(sibling.TaskUUID, sibling))
	}
	return response, nil
}

func (st *StatusService) packageBuild(UUID string, job *monitoring.JobInfo) domain.PackageBuild {
	build := domain.PackageBuild{
		PipelineID:  UUID,
		BuildStatus: st.taskQueue.GetTaskState("build", UUID),
		RepoStatus:  st.taskQueue.GetTaskState("repo", UUID),
	}
	state := domain.DeriveBuildPipelineState(build.BuildStatus, build.RepoStatus)
	if job != nil {
		build.Arch = jobArch(job)
		if build.BuildStatus == "" && build.RepoStatus == "" && domain.IsFinishedState(job.State) {
			state = job.State
		}
	}
	build.State = st.pipelineState(UUID, state)
	return build
}

func (st *StatusService) ISOStatus(UUID string) (string, string, error) {
	isoStatusStr := st.taskQueue.GetTaskState("iso", UUID)
	jobStatus := st.pipelineState(UUID, domain.DeriveISOPipelineState(isoStatusStr))
	return jobStatus, isoStatusStr, nil
}

func (st *StatusService) ImportStatus(UUID string) (string, string, error) {
	importStatusStr := st.taskQueue.GetTaskState("import", UUID)
	jobStatus := st.pipelineState(UUID, domain.DeriveImportPipelineState(importStatusStr))
	return jobStatus, importStatusStr, nil
}
