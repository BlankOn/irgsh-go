package usecase

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blankon/irgsh-go/internal/chief/domain"
	"github.com/blankon/irgsh-go/internal/chief/repository"
	"github.com/blankon/irgsh-go/internal/monitoring"
	"github.com/blankon/irgsh-go/internal/storage"
	"github.com/blankon/irgsh-go/pkg/httputil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSelectTargets(t *testing.T) {
	both := []string{"arm64", "amd64"}
	for _, tc := range []struct {
		supported  string
		configured []string
		want       []buildTarget
	}{
		{"any", both, []buildTarget{{"amd64", false, false}, {"arm64", true, false}}},
		{"any all", both, []buildTarget{{"amd64", false, false}, {"arm64", true, false}}},
		{"linux-any", both, []buildTarget{{"amd64", false, false}, {"arm64", true, false}}},
		{"any-arm64", both, []buildTarget{{"arm64", false, false}}},
		{"gnu-any-any", both, []buildTarget{{"amd64", false, false}, {"arm64", true, false}}},
		{"musl-linux-any kfreebsd-any", both, nil},
		{"all", both, []buildTarget{{"amd64", false, true}}},
		{"arm64 all", both, []buildTarget{{"arm64", false, false}}},
		{"amd64 i386", both, []buildTarget{{"amd64", false, false}}},
		{"i386", both, nil},
		{"any", []string{"arm64"}, []buildTarget{{"arm64", false, false}}},
		{"any", []string{"amd64", "arm64", "amd64"}, []buildTarget{{"amd64", false, false}, {"arm64", true, false}}},
	} {
		assert.Equal(t, tc.want, selectTargets(strings.Fields(tc.supported), tc.configured), "%s on %v", tc.supported, tc.configured)
	}
}

type localStorage struct{ *repository.Storage }

func (s localStorage) CopyFileWithSudo(src, dst string) error {
	return exec.Command("cp", src, dst).Run()
}
func (s localStorage) CopyDirWithSudo(src, dst string) error {
	return exec.Command("cp", "-r", src, dst).Run()
}
func (s localStorage) ChownWithSudo(string) error          { return nil }
func (s localStorage) ChownRecursiveWithSudo(string) error { return nil }

type sentBuild struct {
	uuid, arch string
	payload    domain.Submission
}

type fanOut struct {
	t       *testing.T
	svc     *SubmissionService
	store   *storage.JobStore
	files   localStorage
	sent    []sentBuild
	failFor string
}

func builderOn(arch string) *monitoring.InstanceInfo {
	inst := instance(monitoring.InstanceTypeBuilder, "sinambung", monitoring.StatusOnline)
	inst.Arch = arch
	return inst
}

func newFanOut(t *testing.T, buildArchitectures string, builders ...string) *fanOut {
	t.Helper()
	db, err := storage.NewDB(filepath.Join(t.TempDir(), "irgsh.db"))
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	f := &fanOut{t: t, store: storage.NewJobStore(db, 0), files: localStorage{repository.NewStorage(t.TempDir())}}
	require.NoError(t, os.MkdirAll(f.files.SubmissionsDir(), 0755))
	f.serve(buildArchitectures, builders...)
	return f
}

func (f *fanOut) serve(buildArchitectures string, builders ...string) {
	repo := instance(monitoring.InstanceTypeRepo, "sinambung", monitoring.StatusOnline)
	repo.BuildArchitectures = buildArchitectures
	instances := []*monitoring.InstanceInfo{repo}
	for _, arch := range builders {
		instances = append(instances, builderOn(arch))
	}
	queue := &mockTaskQueue{sendBuildChainFn: func(taskUUID, dist, arch string, payload []byte) error {
		if arch == f.failFor {
			return errors.New("queue down")
		}
		sent := sentBuild{uuid: taskUUID, arch: arch}
		require.NoError(f.t, json.Unmarshal(payload, &sent.payload))
		f.sent = append(f.sent, sent)
		return nil
	}}
	f.svc = NewSubmissionService(queue, f.files, &mockGPGVerifier{}, f.store, nil, nil, registryWith(instances...))
}

func (f *fanOut) submit(architecture string, requested ...string) (domain.SubmitPayloadResponse, error) {
	f.t.Helper()
	tree := f.t.TempDir()
	require.NoError(f.t, os.MkdirAll(filepath.Join(tree, "signed"), 0755))
	require.NoError(f.t, os.WriteFile(filepath.Join(tree, "signed", "foo_1.dsc"),
		[]byte("-----BEGIN PGP SIGNED MESSAGE-----\n\nSource: foo\nArchitecture: "+architecture+"\nVersion: 1\n"), 0644))
	require.NoError(f.t, exec.Command("tar", "-zcf", filepath.Join(f.files.SubmissionsDir(), "blob.tar.gz"), "-C", tree, ".").Run())
	require.NoError(f.t, os.WriteFile(filepath.Join(f.files.SubmissionsDir(), "blob.token"), nil, 0644))
	return f.svc.SubmitPackage(domain.Submission{
		Dist: "sinambung", MaintainerFingerprint: "ABC", PackageName: "foo", PackageVersion: "1", Maintainer: "T",
		Component: "main", ForceVersion: true, Tarball: "blob", Architectures: requested,
	})
}

func httpCode(t *testing.T, err error) int {
	t.Helper()
	var httpErr httputil.HTTPError
	require.ErrorAs(t, err, &httpErr)
	return httpErr.Code
}

func TestSubmitPackage_CreatesOneJobPerArchitecture(t *testing.T) {
	f := newFanOut(t, "amd64 arm64", "amd64", "arm64")
	resp, err := f.submit("any all")
	require.NoError(t, err)

	require.Len(t, f.sent, 2)
	assert.Equal(t, resp.PipelineID, f.sent[0].uuid)
	assert.NotEqual(t, f.sent[0].uuid, f.sent[1].uuid)
	for i, want := range []buildTarget{{"amd64", false, false}, {"arm64", true, false}} {
		sent := f.sent[i]
		assert.Equal(t, want.Arch, sent.arch)
		assert.Equal(t, want, buildTarget{sent.payload.Arch, sent.payload.ArchOnly, false})
		assert.Equal(t, sent.uuid, sent.payload.TaskUUID)
		assert.FileExists(t, f.files.SubmissionTarballPath(sent.uuid))
		assert.Equal(t, domain.PackageBuild{PipelineID: sent.uuid, Arch: want.Arch, State: "PENDING"}, resp.Builds[i])

		job, err := f.store.GetJob(sent.uuid)
		require.NoError(t, err)
		assert.Equal(t, want.Arch, job.Arch)
		assert.Equal(t, resp.PipelineID, job.SubmissionID)
		assert.True(t, job.ForceVersion)
	}
}

func TestSubmitPackage_MissingArm64BuilderDoesNotBlockAmd64(t *testing.T) {
	f := newFanOut(t, "amd64 arm64", "amd64")
	resp, err := f.submit("any")
	require.NoError(t, err)
	require.Len(t, f.sent, 1)
	require.Len(t, resp.Builds, 2)
	assert.Equal(t, "FAILED", resp.Builds[1].State)
	assert.Contains(t, resp.Builds[1].Error, "no arm64 builder worker is online")

	status, err := NewStatusService(&mockTaskQueue{}, nil, f.store).BuildStatus(resp.Builds[1].PipelineID)
	require.NoError(t, err)
	assert.Equal(t, "FAILED", status.State)
	require.Len(t, status.Builds, 2)

	_, err = f.svc.RetryPipeline(resp.Builds[1].PipelineID, "")
	assert.Equal(t, http.StatusUnprocessableEntity, httpCode(t, err), "still no builder")

	f.serve("amd64 arm64", "amd64", "arm64")
	retried, err := f.svc.RetryPipeline(resp.Builds[1].PipelineID, "")
	require.NoError(t, err)
	require.Len(t, f.sent, 2)
	assert.Equal(t, "arm64", f.sent[1].arch)
	assert.True(t, f.sent[1].payload.ArchOnly)
	assert.True(t, f.sent[1].payload.ForceVersion)

	status, err = NewStatusService(&mockTaskQueue{}, nil, f.store).BuildStatus(resp.PipelineID)
	require.NoError(t, err)
	require.Len(t, status.Builds, 2)
	assert.Equal(t, retried.PipelineID, status.Builds[1].PipelineID, "the latest arm64 job is the one that counts")
}

func TestSubmitPackage_QueueFailureForArm64IsRecorded(t *testing.T) {
	f := newFanOut(t, "amd64 arm64", "amd64", "arm64")
	f.failFor = "arm64"
	resp, err := f.submit("any")
	require.NoError(t, err)
	job, err := f.store.GetJob(resp.Builds[1].PipelineID)
	require.NoError(t, err)
	assert.Equal(t, "FAILED", job.State)
}

func TestSubmitPackage_ArchitectureSelection(t *testing.T) {
	t.Run("only arm64 leaves the shared packages to amd64", func(t *testing.T) {
		f := newFanOut(t, "amd64 arm64", "arm64")
		resp, err := f.submit("any all", "arm64")
		require.NoError(t, err)
		require.Len(t, f.sent, 1)
		assert.Equal(t, resp.PipelineID, f.sent[0].uuid)
		assert.Equal(t, buildTarget{"arm64", true, false}, buildTarget{f.sent[0].payload.Arch, f.sent[0].payload.ArchOnly, false})
	})
	t.Run("amd64 only by default", func(t *testing.T) {
		f := newFanOut(t, "", "amd64", "arm64")
		_, err := f.submit("any")
		require.NoError(t, err)
		require.Len(t, f.sent, 1)
		assert.Equal(t, "amd64", f.sent[0].arch)
	})
	for name, tc := range map[string]struct {
		builders     []string
		architecture string
		requested    []string
	}{
		"not configured":        {[]string{"amd64", "arm64"}, "any", []string{"riscv64"}},
		"not supported":         {[]string{"amd64", "arm64"}, "amd64", []string{"arm64"}},
		"supported by nothing":  {[]string{"amd64", "arm64"}, "i386", nil},
		"amd64 builder offline": {[]string{"arm64"}, "any", nil},
		"every builder offline": {nil, "any", nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFanOut(t, "amd64 arm64", tc.builders...)
			_, err := f.submit(tc.architecture, tc.requested...)
			assert.Equal(t, http.StatusUnprocessableEntity, httpCode(t, err))
			assert.Empty(t, f.sent)
			jobs, err := f.store.GetRecentJobs(10)
			require.NoError(t, err)
			assert.Empty(t, jobs)
		})
	}
}

func TestRetryPipeline_ArchitectureAddedLater(t *testing.T) {
	f := newFanOut(t, "", "amd64")
	resp, err := f.submit("any")
	require.NoError(t, err)

	_, err = f.svc.RetryPipeline(resp.PipelineID, "arm64")
	assert.Equal(t, http.StatusUnprocessableEntity, httpCode(t, err), "arm64 is not configured yet")

	f.serve("amd64 arm64", "amd64", "arm64")
	added, err := f.svc.RetryPipeline(resp.PipelineID, "arm64")
	require.NoError(t, err)
	assert.Equal(t, "arm64", f.sent[1].arch)
	assert.True(t, f.sent[1].payload.ArchOnly)
	assert.FileExists(t, f.files.SubmissionTarballPath(added.PipelineID))

	again, err := f.svc.RetryPipeline(added.PipelineID, "amd64")
	require.NoError(t, err)
	assert.Equal(t, "amd64", f.sent[2].arch)
	assert.False(t, f.sent[2].payload.ArchOnly)

	jobs, err := f.store.GetSubmissionJobs(resp.PipelineID)
	require.NoError(t, err)
	assert.Len(t, jobs, 3)
	assert.Equal(t, again.PipelineID, jobs[2].TaskUUID)
}

func TestCancelJob_NamesTheOtherArchitecture(t *testing.T) {
	f := newFanOut(t, "amd64 arm64", "amd64", "arm64")
	resp, err := f.submit("any")
	require.NoError(t, err)
	started := &mockTaskQueue{getTaskStateFn: func(taskName, _ string) string {
		return map[string]string{"build": "STARTED"}[taskName]
	}}
	signal := &mockCancelSignal{}
	cancels := NewCancelService(started, signal, f.store, nil, nil)

	canceled, err := cancels.CancelJob(resp.PipelineID)
	require.NoError(t, err)
	assert.Contains(t, canceled.Message, "the arm64 job of this submission is still running: "+resp.Builds[1].PipelineID)

	job, err := f.store.GetJob(resp.Builds[1].PipelineID)
	require.NoError(t, err)
	assert.Equal(t, "PENDING", job.State, "only the given job is cancelled")
}

func TestBuildJobView_ShowsArchitecture(t *testing.T) {
	view := buildJobView(&storage.JobInfo{Arch: "arm64", State: "FAILED", SubmittedAt: time.Now()}, time.UTC)
	assert.Equal(t, "arm64", view.Arch)
	assert.Equal(t, "FAILED (not queued)", view.StatusText)
	assert.Equal(t, "amd64", buildJobView(&storage.JobInfo{State: "DONE", SubmittedAt: time.Now()}, time.UTC).Arch)
}

func TestDashboard_SharedPackagesShowEveryArchitecture(t *testing.T) {
	f := newFanOut(t, "amd64 arm64", "amd64", "arm64")
	shared, err := f.submit("all")
	require.NoError(t, err)
	require.Len(t, shared.Builds, 1)
	_, err = f.svc.RetryPipeline(shared.PipelineID, "")
	require.NoError(t, err)
	_, err = f.submit("any all")
	require.NoError(t, err)

	repo := instance(monitoring.InstanceTypeRepo, "sinambung", monitoring.StatusOnline)
	repo.DistArchitectures = "amd64 arm64"
	other := instance(monitoring.InstanceTypeRepo, "verbeek", monitoring.StatusOnline)
	other.DistArchitectures = "amd64"
	shown := func(instances ...*monitoring.InstanceInfo) []string {
		var archs []string
		for _, view := range (&DashboardService{taskQueue: &mockTaskQueue{}, jobStore: f.store}).buildJobViews(nil, instances) {
			archs = append(archs, view.Arch)
		}
		return archs
	}
	assert.ElementsMatch(t, []string{"all (amd64, arm64)", "all (amd64, arm64)", "amd64", "arm64"}, shown(other, repo))
	assert.ElementsMatch(t, []string{"all", "all", "amd64", "arm64"}, shown(other), "no repo worker for the dist")
}
