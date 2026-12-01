package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// Retry semantics (rc.3 api-requirements-and-security, Retry Semantics): a
// client MUST respect Retry-After and not retry before it elapses, MUST use
// `retryable` to decide whether to retry, and MUST apply `backoffStrategy`.
//
// The journal judges this for every error the mock WFM answers: it remembers
// the last error answer per client and route, and judges the client's next
// request on that route (JournalEntry.Retry). The test-control endpoint
// PUT /test/fault makes the next answers on a route an error on purpose.

// faultSpec: the next Count answers on Route ("deployments" = GET /deployments,
// "status" = POST .../{DeploymentID}/status) are Status, with Retry-After
// RetryAfter seconds when it is set.
type faultSpec struct {
	Route        string `json:"route"`
	DeploymentID string `json:"deploymentId,omitempty"`
	Status       int    `json:"status"`
	RetryAfter   int    `json:"retryAfter,omitempty"`
	Count        int    `json:"count"`
}

var (
	faultsMu sync.Mutex
	faults   = map[string]*faultSpec{} // spiffeID -> armed fault
)

// PUT /v1alpha2/margo/api/v1/test/fault[?client=<SPIFFE ID>] — NOT part of the
// Margo spec: arms a fault for the caller or for the named client.
func handleTestFault(w http.ResponseWriter, r *http.Request) {
	spiffeID := callerSPIFFEID(r)
	if target := r.URL.Query().Get("client"); target != "" {
		if err := recognizeWFMClient(target); err != nil {
			respondMalformedBody(w, r, "client: "+err.Error())
			return
		}
		spiffeID = target
	}
	var spec faultSpec
	if err := json.NewDecoder(r.Body).Decode(&spec); err != nil || spec.Count < 0 ||
		(spec.Route != "deployments" && spec.Route != "status") || spec.Status < 400 ||
		(spec.Route == "status" && spec.DeploymentID == "") {
		respondMalformedBody(w, r, `expected {"route": "deployments"|"status", "deploymentId"?: "<id>" (status), "status": <4xx|5xx>, "retryAfter"?: <s>, "count": <n>}`)
		return
	}
	faultsMu.Lock()
	faults[spiffeID] = &spec
	faultsMu.Unlock()
	log.Printf("[TestControl] fault armed for %s: next %d answer(s) on %s are %d (Retry-After %d)", spiffeID, spec.Count, spec.Route, spec.Status, spec.RetryAfter)
	respondJSON(w, 200, spec)
}

// serveFault answers the request with the armed fault, if one applies.
func serveFault(w http.ResponseWriter, r *http.Request, route, deploymentID string) bool {
	spiffeID := callerSPIFFEID(r)
	faultsMu.Lock()
	spec := faults[spiffeID]
	applies := spec != nil && spec.Count > 0 && spec.Route == route && (route != "status" || spec.DeploymentID == deploymentID)
	if applies {
		spec.Count--
	}
	faultsMu.Unlock()
	if !applies {
		return false
	}
	if spec.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(spec.RetryAfter))
	}
	respondProblem(w, r, spec.Status, "", http.StatusText(spec.Status), "Fault injected by the conformance test.")
	return true
}

// retryTrack: the last error answer on one client's route.
type retryTrack struct {
	status     int
	at         float64 // when it was answered (unix seconds)
	retryAfter float64 // Retry-After in seconds (0: none)
	retryable  bool
	backoff    string
	body       string  // the request body it answered (POST)
	interval   float64 // when the request it answered was itself a retry: its wait
}

var (
	retryMu    sync.Mutex
	retryState = map[string]*retryTrack{} // "<client> <method> <path>"
	// noRetry: requests answered with retryable: false, kept for
	// noRetryWindow seconds whatever is answered in between, so a device that
	// sends the same request again later (not only next) is seen.
	noRetry = map[string]*retryTrack{}
)

const noRetryWindow = 300

// judgeRetry judges a request against the last error answer on its route, then
// remembers this request's own answer. Verdicts: "pass" or what is wrong.
//
//	retry-after-respected  sent no earlier than Retry-After after the error
//	backoff-applied        exponential: waited longer than before the previous retry
//	not-retried            retryable: false — the same request (same body) is not
//	                       sent again within noRetryWindow seconds
func judgeRetry(client, method, path string, now float64, reqBody []byte, status int, header http.Header, response interface{}) map[string]string {
	key := client + " " + method + " " + path
	retryMu.Lock()
	defer retryMu.Unlock()

	var verdicts map[string]string
	prev := retryState[key]
	elapsed := 0.0
	if prev != nil {
		elapsed = now - prev.at
		verdicts = map[string]string{}
		if prev.retryAfter > 0 {
			if elapsed+0.5 >= prev.retryAfter {
				verdicts["retry-after-respected"] = "pass"
			} else {
				verdicts["retry-after-respected"] = fmt.Sprintf("sent %.1f s after a %d answer with Retry-After: %g", elapsed, prev.status, prev.retryAfter)
			}
		}
		if prev.backoff == "exponential" && prev.interval > 0 {
			if elapsed >= 1.1*prev.interval {
				verdicts["backoff-applied"] = "pass"
			} else {
				verdicts["backoff-applied"] = fmt.Sprintf("waited %.1f s after waiting %.1f s before the previous retry: the wait does not grow (backoffStrategy: exponential)", elapsed, prev.interval)
			}
		}
	}
	if nr := noRetry[key]; nr != nil && method == "POST" {
		if now-nr.at > noRetryWindow {
			delete(noRetry, key)
		} else {
			if verdicts == nil {
				verdicts = map[string]string{}
			}
			if string(reqBody) == nr.body {
				verdicts["not-retried"] = fmt.Sprintf("resent the same request %.1f s after a %d answer with retryable: false", now-nr.at, nr.status)
			} else {
				verdicts["not-retried"] = "pass"
			}
		}
	}

	problem, _ := response.(map[string]interface{})
	retryable, hasRetryable := problem["retryable"].(bool)
	if status >= 400 && hasRetryable {
		backoff, _ := problem["backoffStrategy"].(string)
		ra, _ := strconv.ParseFloat(strings.TrimSpace(header.Get("Retry-After")), 64)
		t := &retryTrack{status: status, at: now, retryAfter: ra, retryable: retryable, backoff: backoff, body: string(reqBody)}
		if prev != nil {
			t.interval = elapsed
		}
		retryState[key] = t
		if !retryable && method == "POST" {
			noRetry[key] = t
		}
	} else {
		delete(retryState, key)
	}
	return verdicts
}
