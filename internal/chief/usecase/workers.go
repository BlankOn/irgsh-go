package usecase

import (
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"

	"github.com/blankon/irgsh-go/internal/config"
	"github.com/blankon/irgsh-go/internal/monitoring"
	"github.com/blankon/irgsh-go/pkg/httputil"
)

type workerNeed struct {
	Type monitoring.InstanceType
	Arch string
}

func (n workerNeed) String() string {
	if n.Arch == "" {
		return string(n.Type)
	}
	return n.Arch + " " + string(n.Type)
}

var (
	importWorkers = []workerNeed{{Type: monitoring.InstanceTypeRepo}}
	isoWorkers    = []workerNeed{{Type: monitoring.InstanceTypeISO}}
)

func packageWorkers(arch string) []workerNeed {
	return []workerNeed{
		{Type: monitoring.InstanceTypeBuilder, Arch: arch},
		{Type: monitoring.InstanceTypeRepo},
	}
}

type onlineDists map[workerNeed][]string

func onlineDistsFrom(instances []*monitoring.InstanceInfo) onlineDists {
	online := onlineDists{}
	for _, inst := range instances {
		if inst == nil || inst.Status != monitoring.StatusOnline || inst.Dist == "" {
			continue
		}
		served := workerNeed{Type: inst.InstanceType}
		if inst.InstanceType == monitoring.InstanceTypeBuilder {
			served.Arch = inst.Arch
			if served.Arch == "" {
				served.Arch = config.DefaultArch
			}
		}
		if !containsString(online[served], inst.Dist) {
			online[served] = append(online[served], inst.Dist)
		}
	}
	for _, dists := range online {
		sort.Strings(dists)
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

func (o onlineDists) missingWorker(dist string, needs []workerNeed) string {
	for _, need := range needs {
		dists := o[need]
		if containsString(dists, dist) {
			continue
		}
		if len(dists) == 0 {
			return fmt.Sprintf("no %s worker is online, so nothing serves dist '%s'", need, dist)
		}
		return fmt.Sprintf("no online %s worker serves dist '%s' (online %s dists: %s)",
			need, dist, need, strings.Join(dists, ", "))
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

func requireOnlineWorkers(reg InstanceRegistry, dist string, needs []workerNeed) error {
	if reg == nil {
		return nil
	}
	online, err := loadOnlineDists(reg)
	if err != nil {
		log.Printf("Could not list online workers: %v\n", err)
		return httputil.NewHTTPError(http.StatusServiceUnavailable,
			"cannot check which workers are online, so the job was not queued; try again")
	}
	if reason := online.missingWorker(dist, needs); reason != "" {
		return httputil.NewHTTPError(http.StatusUnprocessableEntity, reason+"; the job was not queued")
	}
	return nil
}
