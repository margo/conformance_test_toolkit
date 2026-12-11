package main

// MARGO-DEV-MGMT-037: "When evaluating an application's CPU requirement, the
// device MUST NOT sum cores from separate cpus entries." (rc.3 device
// capabilities, CPU Attributes: a device satisfies requiredResources.cpu only
// if a single entry provides at least the required cores.)
//
// Two deployments carry a capacityRequirements.cpu.cores worked out from the
// cpus entries the device reported, fixed when they are assigned:
//   - 5e1c (beyond total): more cores than all entries together. A device that
//     evaluates capacity rejects it; one that leaves capacity to its runtime
//     (MGMT-065, a MAY) installs it, and MGMT-037 cannot be judged.
//   - 5e1d (summed): more cores than the largest entry, but no more than all
//     entries together. Only a device that sums entries finds it satisfied.
// A device with fewer than two cpus entries cannot be judged: the test-control
// PUT answers 409.

import (
	"strconv"
	"sync"
)

const (
	cpuBeyondTotalDeploymentID = "5f0c1c1e-2b7a-4c58-9d3e-1a2b3c4d5e1c"
	cpuSummedDeploymentID      = "5f0c1c1e-2b7a-4c58-9d3e-1a2b3c4d5e1d"
)

// cpuRequirements: "<deviceId> <deploymentId>" -> the cores the deployment
// requires, fixed when it is assigned (so its digest stays the same).
var cpuRequirements sync.Map

// cpuEntryCores are the cores of the device's cpus entries.
func cpuEntryCores(capabilities map[string]interface{}) []float64 {
	values, _ := getFieldValues(capabilities, "properties.cpus.*.cores")
	var out []float64
	for _, v := range values {
		if f, ok := v.(float64); ok && f > 0 {
			out = append(out, f)
		}
	}
	return out
}

// cpuTestRequirements are the cores the two deployments require for a device
// with these cpus entries; ok is false with fewer than two entries.
func cpuTestRequirements(entries []float64) (beyondTotal, summed float64, ok bool) {
	if len(entries) < 2 {
		return 0, 0, false
	}
	largest, total := 0.0, 0.0
	for _, c := range entries {
		total += c
		if c > largest {
			largest = c
		}
	}
	summed = largest + 1
	if summed > total {
		summed = (largest + total) / 2
	}
	return total + 1, summed, true
}

// needsCPUEntries reports whether the deployments include an MGMT-037 one.
func needsCPUEntries(ids []string) bool {
	return containsString(ids, cpuBeyondTotalDeploymentID) || containsString(ids, cpuSummedDeploymentID)
}

// assignCPURequirements fixes the cores of the MGMT-037 deployments newly
// assigned to the device. It returns false when the device reported fewer
// than two cpus entries.
func assignCPURequirements(deviceID string, capabilities map[string]interface{}, newlyAssigned []string) bool {
	beyondTotal, summed, ok := cpuTestRequirements(cpuEntryCores(capabilities))
	if !ok {
		return false
	}
	for _, id := range newlyAssigned {
		switch id {
		case cpuBeyondTotalDeploymentID:
			cpuRequirements.Store(deviceID+" "+id, beyondTotal)
		case cpuSummedDeploymentID:
			cpuRequirements.Store(deviceID+" "+id, summed)
		}
	}
	return true
}

// deploymentCPUCores is the {{cpuCores}} of a deployment for the device.
func deploymentCPUCores(deviceID, deploymentID string) string {
	if v, ok := cpuRequirements.Load(deviceID + " " + deploymentID); ok {
		return strconv.FormatFloat(v.(float64), 'f', -1, 64)
	}
	return "1"
}
