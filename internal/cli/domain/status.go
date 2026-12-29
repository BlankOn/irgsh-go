package domain

type VersionResponse struct {
	Version string `json:"version"`
}

type UploadResponse struct {
	ID string `json:"id"`
}

type PackageBuild struct {
	PipelineID  string `json:"pipelineId"`
	Arch        string `json:"arch"`
	State       string `json:"state"`
	BuildStatus string `json:"buildStatus"`
	RepoStatus  string `json:"repoStatus"`
	Error       string `json:"error"`
}

type SubmitResponse struct {
	PipelineID string         `json:"pipelineId"`
	Builds     []PackageBuild `json:"builds,omitempty"`
	Error      string         `json:"error,omitempty"`
}

type RetryResponse struct {
	PipelineID string         `json:"pipelineId"`
	Builds     []PackageBuild `json:"builds,omitempty"`
	Error      string         `json:"error,omitempty"`
}

// CancelResponse is chief's answer to a cancellation request.
type CancelResponse struct {
	PipelineID string `json:"pipelineId"`
	State      string `json:"state"`
	Message    string `json:"message,omitempty"`
	Error      string `json:"error,omitempty"`
}

type PackageStatus struct {
	PipelineID  string         `json:"pipelineId"`
	JobStatus   string         `json:"jobStatus"`
	BuildStatus string         `json:"buildStatus"`
	RepoStatus  string         `json:"repoStatus"`
	State       string         `json:"state"`
	Builds      []PackageBuild `json:"builds,omitempty"`
}

type ISOStatus struct {
	PipelineID string `json:"pipelineId"`
	JobStatus  string `json:"jobStatus"`
	ISOStatus  string `json:"isoStatus"`
	State      string `json:"state"`
}
