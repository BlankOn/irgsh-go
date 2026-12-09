package usecase

import (
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"

	"github.com/blankon/irgsh-go/internal/monitoring"
	"github.com/blankon/irgsh-go/pkg/httputil"
)

var (
	packageWorkerTypes = []monitoring.InstanceType{monitoring.InstanceTypeBuilder, monitoring.InstanceTypeRepo}
	importWorkerTypes  = []monitoring.InstanceType{monitoring.InstanceTypeRepo}
	isoWorkerTypes     = []monitoring.InstanceType{monitoring.InstanceTypeISO}
)

type onlineDists map[monitoring.InstanceType][]string

func onlineDistsFrom(instances []*monitoring.InstanceInfo) onlineDists {
	seen := map[monitoring.InstanceType]map[string]bool{}
	for _, inst := range instances {
		if inst == nil || inst.Status != monitoring.StatusOnline || inst.Dist == "" {
			continue
		}
		if seen[inst.InstanceType] == nil {
			seen[inst.InstanceType] = map[string]bool{}
		}
		seen[inst.InstanceType][inst.Dist] = true
	}
	online := onlineDists{}
	for instanceType, dists := range seen {
		for dist := range dists {
			online[instanceType] = append(online[instanceType], dist)
		}
		sort.Strings(online[instanceType])
	}
	return online
}

func loadOnlineDists(reg InstanceRegistry) (onlineDists, error) {
	instances, err := reg.ListInstances("", monitoring.StatusOnline)
	if err != nil {
		return nil, err
	}
	return onlineDistsFrom(instances), nil
}

func (o onlineDists) missingWorker(dist string, types []monitoring.InstanceType) string {
	for _, instanceType := range types {
		dists := o[instanceType]
		if containsString(dists, dist) {
			continue
		}
		if len(dists) == 0 {
			return fmt.Sprintf("no %s worker is online, so nothing serves dist '%s'", instanceType, dist)
		}
		return fmt.Sprintf("no online %s worker serves dist '%s' (online %s dists: %s)",
			instanceType, dist, instanceType, strings.Join(dists, ", "))
	}
	return ""
}

func containsString(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}

func requireOnlineWorkers(reg InstanceRegistry, dist string, types []monitoring.InstanceType) error {
	if reg == nil {
		return nil
	}
	online, err := loadOnlineDists(reg)
	if err != nil {
		log.Printf("Could not list online workers: %v\n", err)
		return httputil.NewHTTPError(http.StatusServiceUnavailable,
			"cannot check which workers are online, so the job was not queued; try again")
	}
	if reason := online.missingWorker(dist, types); reason != "" {
		return httputil.NewHTTPError(http.StatusUnprocessableEntity, reason+"; the job was not queued")
	}
	return nil
}
