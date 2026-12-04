package main

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
)

// Operator-driven checks. The operator changes something on the device during
// the run; the mock WFM judges what then reaches it.
//
//	polling               (GET /deployments) the time since the client's previous
//	                      manifest request matches the polling rate armed with
//	                      PUT /test/poll-rate (MARGO-DEV-MGMT-012)
//	capabilities_changed  (PUT /capabilities) "yes" when the report differs from
//	                      the previous report for that device (MARGO-DEV-MGMT-017)
//	labels_stable         (PUT /capabilities) "yes" when the label names equal
//	                      those of the device's previous report (MARGO-DEV-MGMT-038)

type pollTrack struct {
	lastPoll    float64 // previous GET /deployments
	lastStatus  int     // its answer
	lastReport  float64 // latest PUT /capabilities: a restart re-reports, so the interval starts again
	rate        float64 // armed rate in seconds (0: not judged)
	tolerance   float64
	lastCapsKey map[string]string   // deviceId -> previous capabilities body (canonical JSON)
	lastLabels  map[string][]string // deviceId -> label names of the previous report (sorted)
}

var (
	pollMu    sync.Mutex
	pollState = map[string]*pollTrack{} // client SPIFFE ID
)

func pollTrackOf(client string) *pollTrack {
	t := pollState[client]
	if t == nil {
		t = &pollTrack{lastCapsKey: map[string]string{}, lastLabels: map[string][]string{}}
		pollState[client] = t
	}
	return t
}

// PUT /v1alpha2/margo/api/v1/test/poll-rate[?client=<SPIFFE ID>] {"seconds": 30,
// "tolerance": 0.2} — NOT part of the Margo spec: from now on, judge each
// manifest request of the client against this polling rate; 0 stops.
func handleTestPollRate(w http.ResponseWriter, r *http.Request) {
	client := callerSPIFFEID(r)
	if target := r.URL.Query().Get("client"); target != "" {
		if err := recognizeWFMClient(target); err != nil {
			respondMalformedBody(w, r, "client: "+err.Error())
			return
		}
		client = target
	}
	var body struct {
		Seconds   float64 `json:"seconds"`
		Tolerance float64 `json:"tolerance"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Seconds < 0 {
		respondMalformedBody(w, r, `expected {"seconds": <polling rate, 0 to stop>, "tolerance"?: <fraction, default 0.2>}`)
		return
	}
	if body.Tolerance <= 0 {
		body.Tolerance = 0.2
	}
	pollMu.Lock()
	t := pollTrackOf(client)
	t.rate, t.tolerance = body.Seconds, body.Tolerance
	pollMu.Unlock()
	log.Printf("[TestControl] polling rate for %s: %gs (±%g%%)", client, body.Seconds, body.Tolerance*100)
	respondJSON(w, 200, map[string]interface{}{"seconds": body.Seconds, "tolerance": body.Tolerance})
}

// judgePolling: the polling verdict for a manifest request ("" when not judged).
// Only an interval between two manifest requests after the latest capabilities
// report, the previous one answered normally (not a retry), is judged.
func judgePolling(client string, now float64, status int) string {
	pollMu.Lock()
	defer pollMu.Unlock()
	t := pollTrackOf(client)
	verdict := ""
	if t.rate > 0 && t.lastPoll > 0 && t.lastPoll > t.lastReport && t.lastStatus < 400 {
		interval := now - t.lastPoll
		if math.Abs(interval-t.rate) <= t.tolerance*t.rate {
			verdict = "pass"
		} else {
			verdict = fmt.Sprintf("polled %.1f s after the previous manifest request; the configured polling rate is %g s (±%g%%)", interval, t.rate, t.tolerance*100)
		}
	}
	t.lastPoll, t.lastStatus = now, status
	return verdict
}

// capabilitiesChanged: "yes" or "no" against the previous report for the
// device, "" for its first report. Every capabilities report also restarts
// the polling interval.
func capabilitiesChanged(client, deviceID string, now float64, body []byte) string {
	canonical := body
	var v interface{}
	if json.Unmarshal(body, &v) == nil {
		canonical, _ = json.Marshal(v) // map keys sorted: formatting does not count as a change
	}
	pollMu.Lock()
	defer pollMu.Unlock()
	t := pollTrackOf(client)
	t.lastReport = now
	prev, seen := t.lastCapsKey[deviceID]
	t.lastCapsKey[deviceID] = string(canonical)
	switch {
	case !seen:
		return ""
	case prev == string(canonical):
		return "no"
	default:
		return "yes"
	}
}

// labelsStable: "yes" when the label names of this capabilities report equal
// those of the device's previous report, what changed otherwise; "" when there
// is no previous report or neither report has labels (MARGO-DEV-MGMT-038:
// stable label names; the recommended domain prefix is not judged).
func labelsStable(client, deviceID string, body []byte) string {
	var doc struct {
		Labels map[string]interface{} `json:"labels"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return ""
	}
	keys := make([]string, 0, len(doc.Labels))
	for k := range doc.Labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pollMu.Lock()
	defer pollMu.Unlock()
	t := pollTrackOf(client)
	prev, seen := t.lastLabels[deviceID]
	t.lastLabels[deviceID] = keys
	if !seen || len(prev) == 0 && len(keys) == 0 {
		return ""
	}
	in := func(list []string, k string) bool {
		i := sort.SearchStrings(list, k)
		return i < len(list) && list[i] == k
	}
	var added, removed []string
	for _, k := range keys {
		if !in(prev, k) {
			added = append(added, k)
		}
	}
	for _, k := range prev {
		if !in(keys, k) {
			removed = append(removed, k)
		}
	}
	if len(added) == 0 && len(removed) == 0 {
		return "yes"
	}
	return fmt.Sprintf("label names changed since the device's previous report: added [%s], removed [%s]",
		strings.Join(added, ", "), strings.Join(removed, ", "))
}
