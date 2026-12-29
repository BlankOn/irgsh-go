package domain

// SubmitPayloadResponse is the API response after a successful submission.
type SubmitPayloadResponse struct {
	PipelineID string         `json:"pipelineId"`
	Jobs       []string       `json:"jobs,omitempty"`
	Builds     []PackageBuild `json:"builds,omitempty"`
}

type PackageBuild struct {
	PipelineID  string `json:"pipelineId"`
	Arch        string `json:"arch"`
	State       string `json:"state"`
	BuildStatus string `json:"buildStatus,omitempty"`
	RepoStatus  string `json:"repoStatus,omitempty"`
	Error       string `json:"error,omitempty"`
}

// BuildStatusResponse is the API response for package build status queries.
type BuildStatusResponse struct {
	PipelineID  string         `json:"pipelineId"`
	JobStatus   string         `json:"jobStatus"`
	BuildStatus string         `json:"buildStatus"`
	RepoStatus  string         `json:"repoStatus"`
	Builds      []PackageBuild `json:"builds,omitempty"`
	State       string         `json:"state"`
}
