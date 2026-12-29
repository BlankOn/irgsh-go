package usecase

import (
	"bytes"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/blankon/irgsh-go/internal/chief/domain"
	"github.com/blankon/irgsh-go/internal/monitoring"
	"github.com/blankon/irgsh-go/pkg/httputil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func instance(t monitoring.InstanceType, dist string, status monitoring.InstanceStatus) *monitoring.InstanceInfo {
	return &monitoring.InstanceInfo{InstanceType: t, Dist: dist, Status: status}
}

func registryWith(instances ...*monitoring.InstanceInfo) *mockInstanceRegistry {
	return &mockInstanceRegistry{
		listInstancesFn: func(instanceType monitoring.InstanceType, status monitoring.InstanceStatus) ([]*monitoring.InstanceInfo, error) {
			var out []*monitoring.InstanceInfo
			for _, inst := range instances {
				if instanceType != "" && inst.InstanceType != instanceType {
					continue
				}
				if status != "" && inst.Status != status {
					continue
				}
				out = append(out, inst)
			}
			return out, nil
		},
	}
}

func productionWorkers() *mockInstanceRegistry {
	return registryWith(
		instance(monitoring.InstanceTypeBuilder, "sinambung", monitoring.StatusOnline),
		instance(monitoring.InstanceTypeRepo, "sinambung", monitoring.StatusOnline),
		instance(monitoring.InstanceTypeBuilder, "verbeek", monitoring.StatusOnline),
		instance(monitoring.InstanceTypeRepo, "verbeek", monitoring.StatusOffline),
	)
}

func requireHTTPError(t *testing.T, err error, code int, contains ...string) {
	t.Helper()
	var httpErr httputil.HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, code, httpErr.Code)
	for _, s := range contains {
		assert.Contains(t, httpErr.Message, s)
	}
}

func TestOnlineDistsFrom_IgnoresOfflineAndSortsUnique(t *testing.T) {
	online := onlineDistsFrom([]*monitoring.InstanceInfo{
		instance(monitoring.InstanceTypeBuilder, "verbeek", monitoring.StatusOnline),
		instance(monitoring.InstanceTypeBuilder, "sinambung", monitoring.StatusOnline),
		instance(monitoring.InstanceTypeBuilder, "sinambung", monitoring.StatusOnline),
		instance(monitoring.InstanceTypeRepo, "verbeek", monitoring.StatusOffline),
		instance(monitoring.InstanceTypeISO, "", monitoring.StatusOnline),
		nil,
	})

	assert.Equal(t, []string{"sinambung", "verbeek"}, online[workerNeed{Type: monitoring.InstanceTypeBuilder, Arch: "amd64"}])
	assert.Empty(t, online[workerNeed{Type: monitoring.InstanceTypeRepo}])
	assert.Empty(t, online[workerNeed{Type: monitoring.InstanceTypeISO}])
}

func TestMissingWorker(t *testing.T) {
	online := onlineDistsFrom(productionWorkers().mustList(t))

	assert.Empty(t, online.missingWorker("sinambung", packageWorkers("amd64")))
	assert.Equal(t,
		"no online amd64 builder worker serves dist 'sinambungs' (online amd64 builder dists: sinambung, verbeek)",
		online.missingWorker("sinambungs", packageWorkers("amd64")))
	assert.Equal(t,
		"no online repo worker serves dist 'verbeek' (online repo dists: sinambung)",
		online.missingWorker("verbeek", packageWorkers("amd64")))
	assert.Equal(t,
		"no iso worker is online, so nothing serves dist 'sinambung'",
		online.missingWorker("sinambung", isoWorkers))
}

func TestMissingWorker_SeparatesBuilderArchitectures(t *testing.T) {
	arm64Builder := instance(monitoring.InstanceTypeBuilder, "sinambung", monitoring.StatusOnline)
	arm64Builder.Arch = "arm64"
	arm64Repo := instance(monitoring.InstanceTypeRepo, "sinambung", monitoring.StatusOnline)
	arm64Repo.Arch = "arm64"
	online := onlineDistsFrom([]*monitoring.InstanceInfo{arm64Builder, arm64Repo})

	assert.Empty(t, online.missingWorker("sinambung", packageWorkers("arm64")))
	assert.Equal(t,
		"no amd64 builder worker is online, so nothing serves dist 'sinambung'",
		online.missingWorker("sinambung", packageWorkers("amd64")))
	assert.Empty(t, online.missingWorker("sinambung", importWorkers), "a repo worker serves every architecture")

	legacy := onlineDistsFrom(productionWorkers().mustList(t))
	assert.Empty(t, legacy.missingWorker("sinambung", packageWorkers("amd64")))
	assert.NotEmpty(t, legacy.missingWorker("sinambung", packageWorkers("arm64")))
}

func (m *mockInstanceRegistry) mustList(t *testing.T) []*monitoring.InstanceInfo {
	t.Helper()
	instances, err := m.ListInstances("", "")
	require.NoError(t, err)
	return instances
}

func TestRequireOnlineWorkers(t *testing.T) {
	assert.NoError(t, requireOnlineWorkers(nil, "anything", packageWorkers("amd64")))
	assert.NoError(t, requireOnlineWorkers(productionWorkers(), "sinambung", packageWorkers("amd64")))

	err := requireOnlineWorkers(productionWorkers(), "sinambungs", packageWorkers("amd64"))
	requireHTTPError(t, err, http.StatusUnprocessableEntity, "'sinambungs'", "sinambung, verbeek", "not queued")

	failing := &mockInstanceRegistry{
		listInstancesFn: func(monitoring.InstanceType, monitoring.InstanceStatus) ([]*monitoring.InstanceInfo, error) {
			return nil, errors.New("redis down")
		},
	}
	err = requireOnlineWorkers(failing, "sinambung", packageWorkers("amd64"))
	requireHTTPError(t, err, http.StatusServiceUnavailable, "not queued")
}

func TestSubmitPackage_RejectsDistWithoutWorkers(t *testing.T) {
	queued := false
	touched := false
	tq := &mockTaskQueue{sendBuildChainFn: func(string, string, string, []byte) error { queued = true; return nil }}
	fs := &mockFileStorage{
		submissionsDir: t.TempDir(),
		ensureDirFn:    func(string) error { touched = true; return nil },
	}
	svc := NewSubmissionService(tq, fs, &mockGPGVerifier{}, nil, nil, nil, productionWorkers())

	_, err := svc.SubmitPackage(domain.Submission{
		Dist:                  "sinambungs",
		MaintainerFingerprint: "ABCDEF",
		PackageName:           "blankon-edge-monitoring",
		Tarball:               "tarball-1",
	})

	requireHTTPError(t, err, http.StatusUnprocessableEntity, "no online amd64 builder worker serves dist 'sinambungs'")
	assert.False(t, queued, "nothing may be queued for an unserved dist")
	assert.False(t, touched, "the submission is rejected before its files are moved")
}

func TestRetryPipeline_RejectsDistWithoutWorkers(t *testing.T) {
	queued := false
	tq := &mockTaskQueue{sendBuildChainFn: func(string, string, string, []byte) error { queued = true; return nil }}
	js := &mockJobStore{getJobFn: func(string) (*monitoring.JobInfo, error) {
		return &monitoring.JobInfo{TaskUUID: "old", Dist: "verbeek", PackageName: "pkg"}, nil
	}}
	svc := NewSubmissionService(tq, &mockFileStorage{submissionsDir: t.TempDir()}, &mockGPGVerifier{}, js, nil, nil, productionWorkers())

	_, err := svc.RetryPipeline("2026-12-09-162701_abc_ABCDEF_pkg", "")

	requireHTTPError(t, err, http.StatusUnprocessableEntity, "no online repo worker serves dist 'verbeek'")
	assert.False(t, queued)
}

func TestBuildISO_RejectsDistWithoutWorkers(t *testing.T) {
	queued := false
	tq := &mockTaskQueue{sendISOTaskFn: func(string, string, []byte) error { queued = true; return nil }}
	svc := NewSubmissionService(tq, &mockFileStorage{}, &mockGPGVerifier{}, nil, nil, nil, productionWorkers())

	_, err := svc.BuildISO(domain.ISOSubmission{Dist: "sinambung", Branch: "main"})

	requireHTTPError(t, err, http.StatusUnprocessableEntity, "no iso worker is online")
	assert.False(t, queued)
}

func TestImportPackages_ChecksTargetDistWorkers(t *testing.T) {
	var queuedDist string
	tq := &mockTaskQueue{sendImportTaskFn: func(_ string, dist string, _ []byte) error { queuedDist = dist; return nil }}
	svc := NewSubmissionService(tq, &mockFileStorage{}, &mockGPGVerifier{}, nil, nil, nil, productionWorkers())
	submission := domain.ImportSubmission{
		SourceURL:    "http://deb.debian.org/debian",
		SourceDist:   "sid",
		PackageNames: []string{"linux"},
	}

	submission.Dist = "verbeek"
	_, err := svc.ImportPackages(submission)
	requireHTTPError(t, err, http.StatusUnprocessableEntity, "no online repo worker serves dist 'verbeek'")
	assert.Empty(t, queuedDist)

	submission.Dist = "sinambung"
	_, err = svc.ImportPackages(submission)
	require.NoError(t, err)
	assert.Equal(t, "sinambung", queuedDist)
}

func TestDashboard_ExplainsStuckJobs(t *testing.T) {
	now := time.Now()
	jobs := &mockJobStore{getRecentJobsFn: func(int) ([]*monitoring.JobInfo, error) {
		return []*monitoring.JobInfo{
			{TaskUUID: "typo", Dist: "sinambungs", Component: "main", State: "PENDING", SubmittedAt: now},
			{TaskUUID: "served", Dist: "sinambung", Component: "main", State: "PENDING", SubmittedAt: now},
			{TaskUUID: "built", Dist: "verbeek", State: "PENDING", BuildState: "SUCCESS", SubmittedAt: now},
			{TaskUUID: "done", Dist: "sinambungs", State: "DONE", SubmittedAt: now},
		}, nil
	}}
	imports := &mockImportJobStore{recent: []*monitoring.ImportJobInfo{
		{TaskUUID: "imp", Dist: "sid", TargetDist: "verbeek", State: "PENDING", SubmittedAt: now},
	}}
	isos := &mockISOJobStore{getRecentISOJobsFn: func(int) ([]*monitoring.ISOJobInfo, error) {
		return []*monitoring.ISOJobInfo{{TaskUUID: "iso", Dist: "sinambung", State: "PENDING", SubmittedAt: now}}, nil
	}}
	ds, err := NewDashboardService("1.0.0", &mockTaskQueue{}, NewMaintainerService(&mockGPGVerifier{}),
		productionWorkers(), jobs, isos, imports)
	require.NoError(t, err)

	data := ds.buildDashboardData()

	require.Len(t, data.Jobs, 4)
	typo := data.Jobs[0]
	assert.Equal(t, "STUCK", typo.StatusText)
	assert.False(t, typo.ShowSpinner)
	assert.Equal(t, "no online amd64 builder worker serves dist 'sinambungs' (online amd64 builder dists: sinambung, verbeek)", typo.PendingReason)
	assert.Empty(t, data.Jobs[1].PendingReason, "a served dist is just pending")
	assert.True(t, data.Jobs[1].ShowSpinner)
	assert.Equal(t, "no online repo worker serves dist 'verbeek' (online repo dists: sinambung)", data.Jobs[2].PendingReason,
		"a built job only waits for its repo worker")
	assert.Empty(t, data.Jobs[3].PendingReason, "finished jobs are never stuck")

	require.Len(t, data.ImportJobs, 1)
	assert.Equal(t, "STUCK", data.ImportJobs[0].State)
	assert.Contains(t, data.ImportJobs[0].PendingReason, "dist 'verbeek'", "imports are checked against the target dist")

	require.Len(t, data.ISOJobs, 1)
	assert.Equal(t, "STUCK", data.ISOJobs[0].State)
	assert.Contains(t, data.ISOJobs[0].PendingReason, "no iso worker is online")

	var buf bytes.Buffer
	require.NoError(t, ds.RenderIndexHTML(&buf))
	assert.Contains(t, buf.String(), `<div class="pending-reason">no online amd64 builder worker serves dist &#39;sinambungs&#39;`)
}
