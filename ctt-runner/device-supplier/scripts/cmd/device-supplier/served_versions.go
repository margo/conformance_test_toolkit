package main

import (
	"fmt"
	"sort"
	"strconv"
	"sync"
)

// The manifest versions the mock WFM served to each client and the
// deployments each held, so a status report's adoptedManifestVersion can be
// judged (MARGO-DEV-MGMT-086): installing/installed/failed/pending report a
// version that held the deployment; removing/removed report one that did not.
// The first serving of a version is kept: a negative fixture that serves an
// old version number again does not replace what that version held.
var (
	servedVersionsMu sync.Mutex
	servedVersions   = map[string]map[int]map[string]bool{} // client -> manifestVersion -> deploymentIds
)

func recordServedVersion(client string, manifest map[string]interface{}) {
	mv, err := strconv.Atoi(fmt.Sprintf("%v", manifest["manifestVersion"]))
	if err != nil {
		return
	}
	ids := map[string]bool{}
	forEachDeployment(manifest, func(d map[string]interface{}, _ int) {
		if id, ok := d["deploymentId"].(string); ok {
			ids[id] = true
		}
	})
	servedVersionsMu.Lock()
	defer servedVersionsMu.Unlock()
	if servedVersions[client] == nil {
		servedVersions[client] = map[int]map[string]bool{}
	}
	if _, seen := servedVersions[client][mv]; !seen {
		servedVersions[client][mv] = ids
	}
}

// servedVersionFacts adds manifestVersionsHolding / manifestVersionsWithout
// for the deployment (only when versions were served to the client).
func servedVersionFacts(client, deploymentID string, facts map[string][]string) {
	servedVersionsMu.Lock()
	defer servedVersionsMu.Unlock()
	versions := servedVersions[client]
	if len(versions) == 0 {
		return
	}
	keys := make([]int, 0, len(versions))
	for v := range versions {
		keys = append(keys, v)
	}
	sort.Ints(keys)
	holding, without := []string{}, []string{}
	for _, v := range keys {
		if versions[v][deploymentID] {
			holding = append(holding, strconv.Itoa(v))
		} else {
			without = append(without, strconv.Itoa(v))
		}
	}
	facts["manifestVersionsHolding"], facts["manifestVersionsWithout"] = holding, without
	facts["manifestVersionsFloor"] = []string{strconv.Itoa(keys[0])}
}
