package usecase

import (
	"testing"

	"github.com/blankon/irgsh-go/internal/chief/domain"
	"github.com/blankon/irgsh-go/internal/monitoring"
	"github.com/stretchr/testify/assert"
)

func TestRepoInfo_ReportsThePublishedArchitectures(t *testing.T) {
	instances := []*monitoring.InstanceInfo{{
		Dist:      "verbeek",
		PublicURL: "http://repo.test", DistComponents: "main", DistArchitectures: "amd64 arm64",
	}}

	assert.Equal(t, domain.RepoInfo{
		PublicURL: "http://repo.test", DistCodename: "verbeek", DistComponents: "main", DistArchitectures: "amd64 arm64",
	}, repoInfoFor(instances, "verbeek"))
	assert.Equal(t, domain.RepoInfo{}, repoInfoFor(instances, "sid"))
}
