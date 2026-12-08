package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	certDir = "./certs"
)

// WFMServer is the mock WFM server base URL; defaults below, overridable via -url.
var WFMServer = "https://localhost:3001/v1alpha2/margo"

// MIAFServer is the MIAF mTLS base URL for mtls:true steps; set via -miaf-url,
// otherwise the same as WFMServer.
var MIAFServer = ""

// ClaimedAppVersion is the artifact/app version under test, set via -claimed-app-version.
var ClaimedAppVersion = "unknown"

// GroupName is the test group being run (from -group); shown in the report.
var GroupName = ""

// ObservedDevice is the SPIFFE ID of the real device seen in the mock WFM's
// request journal (set by observe steps); shown in the report.
var ObservedDevice = ""

// CTTMargoVersion is the Margo spec version this conformance tool validates against, set via -ctt-margo-version.
var CTTMargoVersion = "unknown"

// verbose gates printing the full JSON response body for every step; set from -verbose in main().
var verbose bool

// tlsSkipClient returns an HTTP client that skips TLS verification.
// Required because the mock-server uses a self-signed certificate.
func tlsSkipClient() *http.Client {
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // self-signed cert in test env
		},
	}
}

// Test structures (data-driven)
type TestScenario struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	Description string     `json:"description"`
	// CRIds lists the Margo conformance requirement IDs this scenario exercises;
	// surfaced in the HTML report's coverage summary. A step may add its own.
	CRIds       []string   `json:"crIds,omitempty"`
	FixedFirst  bool       `json:"fixed_first,omitempty"`
	// Optional: when true, a poll timeout or step failure is recorded as "skip"
	// rather than "fail" — the scenario requires a precondition (e.g. vendor
	// device already configured) that may not be present on every machine.
	Optional         bool       `json:"optional,omitempty"`
	// SigningKey / SigningAlgorithm apply to every step in the scenario unless a
	// step overrides them. Used to exercise the non-default RFC 9421 signature
	// algorithms (MI-012 ecdsa-p384-sha384, MI-014 rsa-v1_5-sha256).
	SigningKey       string     `json:"signing_key,omitempty"`
	SigningAlgorithm string     `json:"signing_algorithm,omitempty"`
	Steps            []TestStep `json:"steps"`
}

type TestStep struct {
	ID                        string                 `json:"id"`
	Name                      string                 `json:"name"`
	CRIds                     []string               `json:"crIds,omitempty"`
	Method                    string                 `json:"method"`
	Endpoint                  string                 `json:"endpoint"`
	RequestBody               map[string]interface{} `json:"request_body,omitempty"`
	Headers                   map[string]string      `json:"headers,omitempty"`
	SkipSigning               bool                   `json:"skip_signing,omitempty"`
	SkipCertificateInjection  bool                   `json:"skip_certificate_injection,omitempty"`
	ExpectedStatus            int                    `json:"expected_status"`
	AcceptedStatuses          []int                  `json:"accepted_statuses,omitempty"`
	Validations               []StepValidation       `json:"validations"`
	ExtractContext            map[string]string      `json:"extract_context,omitempty"`
	// ExpectManifestRejected / ExpectManifestAccepted assert the verdict a
	// conformant device client MUST reach on the desired-state manifest in this
	// step's response (see evaluateManifest). "Rejected" passes when the
	// manifest violates a rule a client MUST enforce (bad digest algorithm,
	// digest that doesn't match the artifact, non-increasing manifestVersion);
	// "Accepted" passes when it does not — used to prove a client MUST proceed
	// despite a difference the spec says is not an integrity signal (sizeBytes).
	ExpectManifestRejected    bool                   `json:"expect_manifest_rejected,omitempty"`
	ExpectManifestAccepted    bool                   `json:"expect_manifest_accepted,omitempty"`
	// SigningKey / SigningAlgorithm override the scenario-level signing config
	// for this one step (see TestScenario). MI-012 / MI-014.
	SigningKey       string `json:"signing_key,omitempty"`
	SigningAlgorithm string `json:"signing_algorithm,omitempty"`
	// VerifyTLS makes this step verify the server's TLS certificate against the
	// fetched root CA (certs/ca-cert.pem) instead of skipping verification.
	// ExpectTransportError passes the step when the request fails at the
	// transport layer (e.g. the server cert doesn't chain to the trusted CA).
	// Together they cover MI-018.
	VerifyTLS            bool `json:"verify_tls,omitempty"`
	ExpectTransportError bool `json:"expect_transport_error,omitempty"`
	// MTLS: MIAF transport — present this suite's client SVID
	// (certDir/svid-{cert,key}.pem) and verify the WFM's SVID against
	// certDir/svid-ca.pem, instead of RFC 9421 signing. See mtlsClient() in
	// signing.go. Mutually exclusive with SkipSigning/SigningKey/VerifyTLS,
	// which are all RFC-9421-flow concepts that don't apply under MIAF.
	MTLS bool `json:"mtls,omitempty"`
	// SvidSource selects the client identity an mtls step presents:
	//   ""/"refreshed" the SVID installed by Setup Identity
	//   "previous"     the SVID it replaced (SVID Rotation scenario)
	//   "untrusted"    a certificate with our SPIFFE ID that the MIS did not issue
	//   "none"         no client certificate at all
	// "previous"/"refreshed" steps are reported as NOT RUN when no SVID was rotated.
	SvidSource string `json:"svid_source,omitempty"`
	// Observe: instead of sending a request, judge what a real device sent to
	// the mock WFM (see observe.go).
	Observe *ObserveSpec `json:"observe,omitempty"`
	// Operator: the person running the CTT changes a device setting the
	// device does not report, and confirms it (see operator_prompt.go).
	Operator *OperatorSpec `json:"operator,omitempty"`
	// SkipScenarioOnStatus: when the answer has one of these status codes
	// (e.g. "409"), the rest of the scenario is NOT RUN with the given reason
	// (a test-control step that finds the mock cannot do what the scenario needs).
	SkipScenarioOnStatus map[string]string `json:"skip_scenario_on_status,omitempty"`
	// Poll retries this step until all Until conditions are met or TimeoutSeconds
	// elapses. Mirrors the wfm-supplier JS runner's poll field.
	Poll *PollConfig `json:"poll,omitempty"`
}

// PollConfig drives repeated retries for a step until conditions are satisfied.
type PollConfig struct {
	IntervalSeconds int              `json:"interval_seconds"`
	TimeoutSeconds  int              `json:"timeout_seconds"`
	Until           []StepValidation `json:"until"`
}

type StepValidation struct {
	Field     string      `json:"field"`
	Operation string      `json:"operation"`
	Value     interface{} `json:"value,omitempty"`
}

type TestResult struct {
	ScenarioID   string      `json:"scenario_id"`
	ScenarioName string      `json:"scenario_name"`
	StepID       string      `json:"step_id"`
	StepName     string      `json:"step_name"`
	CRIds        []string    `json:"crIds,omitempty"`
	Method       string      `json:"method,omitempty"`
	Endpoint     string      `json:"endpoint,omitempty"`
	Expected     int         `json:"expected_status,omitempty"`
	Status       string      `json:"status"` // "pass", "fail"
	Reason       string      `json:"reason,omitempty"`
	StatusCode   int         `json:"status_code"`
	Response     interface{} `json:"response,omitempty"`
	Timestamp    string      `json:"timestamp"`
}

// Test runner context (stores data between steps)
type TestContext struct {
	ClientID     string
	Capabilities map[string]interface{}
	Deployments  []string
	Data         map[string]interface{}
}

// Keys of TestContext.Data. deviceClientKey is also the {deviceClient} variable
// the test cases set with extract_context and use in endpoints.
const (
	deviceClientKey        = "deviceClient"
	deviceAddrKey          = "deviceAddr"
	observeMarkKey         = "_observeMark"
	skipScenarioKey        = "_skipScenario"
	ownClientKey           = "_ownClientRequests"
	seenManifestVersionKey = "_seenManifestVersion"
	signingKeyKey          = "_signingKey"
	signingAlgorithmKey    = "_signingAlgorithm"
)

// ===== MAIN TEST RUNNER =====

func main() {
	// --declarations-summary [cert-dir]: for the CTT CLI, before it asks the
	// person running the CTT to confirm the declarations (see declarations.go).
	if len(os.Args) > 1 && os.Args[1] == "--declarations-summary" {
		dir := "certs"
		if len(os.Args) > 2 {
			dir = os.Args[2]
		}
		printDeclarationSummary(dir)
		return
	}

	// CLI flags for filtering
	urlFlag := flag.String("url", WFMServer, "Mock WFM Server base URL (e.g. https://192.168.1.10:3001/v1alpha2/margo)")
	miafURLFlag := flag.String("miaf-url", "", "MIAF mTLS base URL for mtls:true steps (e.g. https://192.168.1.10:3003/v1alpha2/margo); defaults to -url if unset")
	scenarioFilter := flag.String("scenario", "", "Run only the scenario with this ID (e.g. scenario-onboarding)")
	stepFilter := flag.String("step", "", "Run only the step with this ID within the matched scenario (e.g. step-1.2)")
	scenariosFile := flag.String("file", "device-scenarios/test-scenarios.json", "Path to test scenarios JSON file")
	flexibleOrder := flag.Bool("flexible-order", false, "Run the one scenario marked \"fixed_first\" first, then run all remaining scenarios in a random relative order (proves the mock server doesn't require a fixed call sequence). Opt-in; default behavior is unchanged.")
	seedFlag := flag.Int64("seed", 0, "Random seed for -flexible-order shuffling (0 = derive from current time; the seed actually used is always printed for reproducibility)")
	clientIDFlag := flag.String("client-id", "", "Pre-existing clientId to seed {clientId} with instead of onboarding fresh. Lets you run scenario files one at a time by hand: run onboarding.json first, copy the clientId it prints, then pass it here for subsequent files.")
	verboseFlag := flag.Bool("verbose", false, "Print the full JSON response body (plus response headers) for every step. Useful when running one scenario file at a time by hand to inspect exactly what the server returned.")
	claimedAppVersionFlag := flag.String("claimed-app-version", "unknown", "Claimed App Version — the artifact/app version under test, from the selected group's group.json")
	groupFlag := flag.String("group", "", "Name of the test group being run; shown in the report")
	cttMargoVersionFlag := flag.String("ctt-margo-version", "1.0.0-rc.3", "CTT Margo Version — the Margo spec version this conformance tool validates against")
	flag.Parse()
	WFMServer = *urlFlag
	MIAFServer = *urlFlag
	if *miafURLFlag != "" {
		MIAFServer = *miafURLFlag
	}
	verbose = *verboseFlag
	ClaimedAppVersion = *claimedAppVersionFlag
	GroupName = *groupFlag
	CTTMargoVersion = *cttMargoVersionFlag

	if err := ensureCertificates(); err != nil {
		log.Fatalf("Error preparing certificates: %v", err)
	}

	// Load test scenarios from JSON file
	scenarios, err := loadScenarios(*scenariosFile)
	if err != nil {
		log.Fatalf("Error loading test scenarios: %v", err)
	}

	if len(scenarios) == 0 {
		log.Fatal("No test scenarios found")
	}
	// Declarations belong to a device under test: only groups with observe
	// steps judge one (self-check groups test the CTT's own device client).
	for _, sc := range scenarios {
		for _, st := range sc.Steps {
			if st.Observe != nil {
				runJudgesRealDevice = true
			}
		}
	}

	fmt.Println(`
╔══════════════════════════════════════════════════════════════════════════════╗
║              Device Supplier Conformance Test Runner                         ║
║                   Data-Driven Test Framework                                 ║
║                                                                              ║
╚══════════════════════════════════════════════════════════════════════════════╝
	`)
	fmt.Printf("Mock WFM (health):        %s\n", WFMServer)
	fmt.Printf("Management Interface/mTLS: %s\n", MIAFServer)
	fmt.Printf("Spec: Margo Workload Management API %s\n", CTTMargoVersion)
	fmt.Printf("Claimed App Version: %s  ·  CTT Margo Version: %s\n", ClaimedAppVersion, CTTMargoVersion)
	if ClaimedAppVersion != "unknown" && ClaimedAppVersion != CTTMargoVersion {
		fmt.Printf("\033[32m⚠ Version Mismatch: Claimed App Version (%s) differs from CTT Margo Version (%s)\033[0m\n", ClaimedAppVersion, CTTMargoVersion)
	}

	// Wait for server to be ready
	if !waitForServer(5 * time.Second) {
		log.Fatalf("❌ WFM Server not responding at %s", WFMServer)
	}
	fmt.Println("✅ WFM Server is ready")
	fmt.Println()

	// Run all test scenarios
	var allResults []TestResult
	passCount := 0
	failCount := 0

	if *flexibleOrder {
		allResults, passCount, failCount = runFlexibleOrder(scenarios, *scenarioFilter, *stepFilter, *seedFlag)
	} else {
		for _, scenario := range scenarios {
			// Apply scenario filter
			if *scenarioFilter != "" && scenario.ID != *scenarioFilter {
				continue
			}

			ctx := &TestContext{
				ClientID: *clientIDFlag,
				Data:     make(map[string]interface{}),
			}

			results, p, f := runScenarioSteps(scenario, ctx, *stepFilter)
			allResults = append(allResults, results...)
			passCount += p
			failCount += f
		}
	}

	// Print summary
	covered, attempted := crIDCoverage(allResults)
	fmt.Println(`╔══════════════════════════════════════════════════════════════════════════════╗`)
	fmt.Printf("║  Test Results: %d PASSED, %d FAILED (Total: %d)\n", passCount, failCount, passCount+failCount)
	fmt.Printf("║  Requirements passing: %d of %d\n", len(covered), len(attempted))
	fmt.Println(`╚══════════════════════════════════════════════════════════════════════════════╝`)

	// Save results to file
	saveResults(allResults)

	if failCount > 0 {
		os.Exit(1)
	}
}

// runScenarioSteps runs every step of a single scenario against ctx, printing
// progress and accumulating pass/fail counts. Shared by the default sequential
// runner and runFlexibleOrder so both paths execute steps identically.
func runScenarioSteps(scenario TestScenario, ctx *TestContext, stepFilter string) ([]TestResult, int, int) {
	fmt.Printf("▶ Running Scenario: %s (%s)\n", scenario.Name, scenario.ID)
	fmt.Printf("  Description: %s\n", scenario.Description)

	// Scenario-level signing config, read by executeStep (a step may override).
	ctx.Data[signingKeyKey] = scenario.SigningKey
	ctx.Data[signingAlgorithmKey] = scenario.SigningAlgorithm

	var results []TestResult
	pass, fail := 0, 0

	for _, step := range scenario.Steps {
		// Apply step filter
		if stepFilter != "" && step.ID != stepFilter {
			continue
		}

		fmt.Printf("  → Step: %s\n", step.Name)

		result := runStep(step, ctx)
		result.ScenarioID = scenario.ID
		result.ScenarioName = scenario.Name
		// A step is evidence only for the requirements it lists itself; the
		// scenario's list is a summary of its steps, not inherited by them.
		result.CRIds = mergeCRIds(step.CRIds)

		// Optional scenarios: convert "fail" to "skip" so the report distinguishes
		// a precondition-missing scenario from a genuine conformance failure.
		if scenario.Optional && result.Status == "fail" {
			result.Status = "skip"
			result.Reason = "precondition not met (optional scenario): " + result.Reason
		}

		results = append(results, result)

		if verbose {
			if respJSON, err := json.MarshalIndent(result.Response, "    ", "  "); err == nil {
				fmt.Printf("    ↳ HTTP %d response:\n    %s\n", result.StatusCode, respJSON)
			}
		}

		if result.Status == "pass" && (step.Observe != nil || step.Operator != nil) {
			fmt.Printf("    ✅ PASS - %s\n", result.Reason)
			pass++
		} else if result.Status == "pass" {
			fmt.Printf("    ✅ PASS - HTTP %d (Expected: %d)\n", result.StatusCode, step.ExpectedStatus)
			pass++
		} else if result.Status == "skip" {
			fmt.Printf("    ⏭  NOT RUN - %s\n", result.Reason)
		} else {
			fmt.Printf("    ❌ FAIL - %s\n", result.Reason)
			fail++
		}
	}

	fmt.Println()
	return results, pass, fail
}

// runFlexibleOrder runs the one scenario marked "fixed_first" (if any) first,
// capturing its clientId into a context shared by every other scenario, then
// runs the remaining scenarios in a random relative order. Only ClientID is
// shared globally — each scenario still gets its own empty Data map, so any
// scenario-local extractions (deploymentId, digest, etc.) stay scenario-local
// and self-contained regardless of run order.
func runFlexibleOrder(scenarios []TestScenario, scenarioFilter, stepFilter string, seed int64) ([]TestResult, int, int) {
	var filtered []TestScenario
	for _, s := range scenarios {
		if scenarioFilter != "" && s.ID != scenarioFilter {
			continue
		}
		filtered = append(filtered, s)
	}

	var first []TestScenario
	var rest []TestScenario
	for _, s := range filtered {
		if s.FixedFirst {
			first = append(first, s)
		} else {
			rest = append(rest, s)
		}
	}
	if len(first) > 1 {
		log.Fatalf("❌ -flexible-order requires at most one scenario marked \"fixed_first\": true, found %d", len(first))
	}

	var allResults []TestResult
	passCount, failCount := 0, 0
	var sharedClientID string

	if len(first) == 1 {
		fmt.Println("🔒 Fixed-first phase (runs before any shuffled scenario):")
		ctx := &TestContext{Data: make(map[string]interface{})}
		results, p, f := runScenarioSteps(first[0], ctx, stepFilter)
		allResults = append(allResults, results...)
		passCount += p
		failCount += f
		sharedClientID = ctx.ClientID
	} else {
		fmt.Println("⚠ No scenario marked fixed_first found in the filtered set — {clientId} will be empty in shuffled scenarios.")
	}

	if seed == 0 {
		seed = time.Now().UnixNano()
	}
	rng := rand.New(rand.NewSource(seed))
	rng.Shuffle(len(rest), func(i, j int) { rest[i], rest[j] = rest[j], rest[i] })

	order := make([]string, len(rest))
	for i, s := range rest {
		order[i] = s.ID
	}
	fmt.Printf("🔀 Randomized order (seed=%d): %v\n\n", seed, order)

	for _, scenario := range rest {
		ctx := &TestContext{ClientID: sharedClientID, Data: make(map[string]interface{})}
		results, p, f := runScenarioSteps(scenario, ctx, stepFilter)
		allResults = append(allResults, results...)
		passCount += p
		failCount += f
	}

	return allResults, passCount, failCount
}

// ===== TEST EXECUTION =====

// executeStep runs exactly one step of one scenario against the WFM under
// test and returns a filled-in TestResult (pass/fail plus everything needed
// runStep wraps executeStep with optional poll/retry logic (step.Poll).
// When Poll is nil it behaves identically to a direct executeStep call.
func runStep(step TestStep, ctx *TestContext) TestResult {
	if r, failed := failedScenario(step, ctx); failed {
		return r
	}
	if step.Operator != nil {
		return runOperator(step, ctx)
	}
	if step.Observe != nil {
		return runObserve(step, ctx)
	}
	if reason, _ := ctx.Data[skipScenarioKey].(string); reason != "" {
		return TestResult{StepID: step.ID, StepName: step.Name, Method: step.Method, Endpoint: step.Endpoint,
			Timestamp: time.Now().UTC().Format(time.RFC3339), Status: "skip", Reason: "not applicable: " + reason}
	}
	// A change made through the test-control endpoints starts a new observation
	// window. The mark is taken once the change is made: a device request
	// answered just before it belongs to the old state and must not be judged
	// against the new one.
	if strings.Contains(step.Endpoint, "/api/v1/test/") {
		defer markJournal(ctx)
	}
	if step.Poll == nil {
		result := executeStep(step, ctx)
		if reason, ok := step.SkipScenarioOnStatus[strconv.Itoa(result.StatusCode)]; ok {
			ctx.Data[skipScenarioKey] = reason
			result.Status, result.Reason = "skip", "not applicable: "+reason
		}
		return result
	}

	interval := time.Duration(step.Poll.IntervalSeconds) * time.Second
	if interval == 0 {
		interval = 5 * time.Second
	}
	timeout := time.Duration(step.Poll.TimeoutSeconds) * time.Second
	if timeout == 0 {
		timeout = 60 * time.Second
	}

	for _, cond := range step.Poll.Until {
		if !validationOperations[cond.Operation] {
			return TestResult{StepID: step.ID, StepName: step.Name, Status: "fail",
				Reason: fmt.Sprintf("unsupported validation operation in poll.until: %q (field '%s')", cond.Operation, cond.Field)}
		}
	}

	deadline := time.Now().Add(timeout)
	var last TestResult
	for {
		last = executeStep(step, ctx)
		allMet := last.Status == "pass"
		if allMet && len(step.Poll.Until) > 0 {
			// Re-check until conditions against the fresh response data
			for _, cond := range step.Poll.Until {
				if !validateResponse(last.Response, cond, ctx) {
					allMet = false
					break
				}
			}
		}
		if allMet {
			return last
		}
		if time.Now().After(deadline) {
			last.Status = "fail"
			last.Reason = fmt.Sprintf("poll timed out after %s: %s", timeout, last.Reason)
			return last
		}
		fmt.Printf("    ⏳ polling... retrying in %s\n", interval)
		time.Sleep(interval)
	}
}

// to print and report it). It's the device-supplier persona's equivalent of
// run_wfm_scenarios.js's runStep() on the wfm-supplier side — same overall
// job, just simulating a device/WFM-Client here instead of a WFM. It's one
// long function because it's a single linear pipeline with an early-return
// on the first failure at each stage, in this order:
//
//  1. Build the request: substitute {context} placeholders into the step's
//     endpoint and body (interpolateContext/interpolateContextInObject), and
//     — unless the step opts out via skip_certificate_injection, which
//     negative tests use to send a bad value on purpose — resolve any
//     "certificate" field from a file path into actual PEM content.
//  2. Authenticate the request: RFC 9421-sign it (Content-Digest +
//     Signature/Signature-Input headers) unless the step sets skip_signing
//     or mtls — MIAF steps skip signing entirely and instead present a
//     client SVID at the TLS layer (see mtlsClient() in signing.go), so the
//     two auth modes are mutually exclusive per step.
//  3. Pick the right HTTP client: plain TLS-skipping by default, an
//     mTLS-presenting client for MIAF steps, or a CA-verifying client for
//     the MI-018 "does this device trust the real server cert" checks.
//  4. Send it and read back the response (or, for expect_transport_error
//     steps, confirm the connection failed rather than getting a response —
//     e.g. proving an mTLS peer without a valid cert is rejected before any
//     HTTP semantics are reached at all).
//  5. Decide pass/fail: status code against step.ExpectedStatus, then run
//     every entry in step.Validations, then (if the step names a desired-
//     state manifest in its response) check it against evaluateManifest()'s
//     spec-conformance rules via ExpectManifestRejected/ExpectManifestAccepted.
//  6. Pull values out of the response into `ctx` via step.ExtractContext, so
//     a later step in the same scenario can reference them.
func executeStep(step TestStep, ctx *TestContext) TestResult {
	result := TestResult{
		StepID:     step.ID,
		StepName:   step.Name,
		Method:     step.Method,
		Expected:   step.ExpectedStatus,
		Timestamp:  time.Now().UTC().Format(time.RFC3339),
		StatusCode: 0,
	}

	// Prepare endpoint with context interpolation
	endpoint := interpolateContext(step.Endpoint, ctx)
	result.Endpoint = endpoint

	// Prepare request body
	var bodyReader io.Reader
	var bodyBytes []byte
	if step.RequestBody != nil {
		body := interpolateContextInObject(step.RequestBody, ctx)
		
		// Resolve cert path values (e.g. ./certs/device-cert.pem) to PEM content.
		// Negative tests can opt out via skip_certificate_injection to keep literal strings.
		if certRaw, hasCert := body["certificate"]; hasCert && !step.SkipCertificateInjection {
			if certPath, ok := certRaw.(string); ok {
				resolvedCert, certErr := resolveCertificateValue(certPath)
				if certErr != nil {
					result.Status = "fail"
					result.Reason = certErr.Error()
					return result
				}
				body["certificate"] = resolvedCert
			}
		}
		
		bodyBytes, _ = json.Marshal(body)
		bodyReader = bytes.NewReader(bodyBytes)
		result.Response = body
	}

	// Create HTTP request. An endpoint may be an absolute URL (used by MI-018 to
	// hit the untrusted-CA listener) or a path relative to WFMServer.
	// mtls:true steps use MIAFServer (port 3003) when -miaf-url is set, so the
	// TLS handshake goes to the RequireAndVerifyClientCert listener and the SVID
	// is actually presented; falls back to WFMServer when -miaf-url is not set.
	base := WFMServer
	if step.MTLS && MIAFServer != "" {
		base = MIAFServer
	}
	reqURL := base + endpoint
	if strings.HasPrefix(endpoint, "http://") || strings.HasPrefix(endpoint, "https://") {
		reqURL = endpoint
	}
	req, err := http.NewRequest(step.Method, reqURL, bodyReader)
	if err != nil {
		result.Status = "fail"
		result.Reason = fmt.Sprintf("Failed to create request: %v", err)
		return result
	}

	// Add headers
	req.Header.Set("Content-Type", "application/json")

	// RFC 9421: sign all requests (adds Signature-Input, Signature, Content-Digest)
	// unless skip_signing is true, or this step uses MIAF transport instead
	// (mtls: true) — MIAF has no per-request signing at all, auth is the mTLS
	// handshake itself (see mtlsClient() below).
	if !step.SkipSigning && !step.MTLS {
		keyPath := firstNonEmpty(step.SigningKey, ctxString(ctx, signingKeyKey), getDeviceKeyPath())
		alg := firstNonEmpty(step.SigningAlgorithm, ctxString(ctx, signingAlgorithmKey))
		if err := signRequest(req, bodyBytes, keyPath, alg); err != nil {
			result.Status = "fail"
			result.Reason = fmt.Sprintf("Failed to sign request: %v", err)
			return result
		}
	}

	// Add custom headers from test definition (after signing so they can override if needed)
	for key, value := range step.Headers {
		req.Header.Set(key, interpolateHeaderValue(value, ctx))
	}

	// Execute request. Default client skips TLS verification (self-signed mock
	// cert); verify_tls swaps in a client that checks the server cert against
	// the fetched root CA (MI-018); mtls swaps in a client that presents our
	// SVID and verifies the WFM's SVID against the trust bundle CA (MIAF).
	client := tlsSkipClient()
	if step.MTLS {
		if reason := svidSourceBlocker(step.SvidSource); reason != "" {
			result.Status = "skip"
			result.Reason = reason
			return result
		}
		mc, mcErr := mtlsClient(step.SvidSource)
		if mcErr != nil {
			result.Status = "fail"
			result.Reason = fmt.Sprintf("could not build mTLS client: %v", mcErr)
			return result
		}
		client = mc
	} else if step.VerifyTLS {
		vc, vcErr := caVerifyingClient()
		if vcErr != nil {
			result.Status = "fail"
			result.Reason = fmt.Sprintf("could not build CA-verifying client: %v", vcErr)
			return result
		}
		client = vc
	}
	resp, err := client.Do(req)
	if err != nil {
		if step.ExpectTransportError {
			// A server that cannot be reached proves nothing about what it refuses.
			var opErr *net.OpError
			if errors.As(err, &opErr) && opErr.Op == "dial" {
				result.Status = "fail"
				result.Reason = fmt.Sprintf("the server could not be reached, so the refusal could not be tested: %v", err)
				return result
			}
			result.Status = "pass"
			result.Reason = fmt.Sprintf("connection refused as expected: %v", err)
			return result
		}
		result.Status = "fail"
		result.Reason = fmt.Sprintf("Request failed: %v", err)
		return result
	}
	defer resp.Body.Close()
	if step.ExpectTransportError {
		result.StatusCode = resp.StatusCode
		for _, accepted := range step.AcceptedStatuses {
			if resp.StatusCode == accepted {
				result.Status = "pass"
				result.Reason = fmt.Sprintf("refused with HTTP %d", resp.StatusCode)
				return result
			}
		}
		result.Status = "fail"
		result.Reason = fmt.Sprintf("expected the connection to be refused but the request was answered (HTTP %d)", resp.StatusCode)
		return result
	}

	result.StatusCode = resp.StatusCode

	// Read response body
	respBody, _ := io.ReadAll(resp.Body)
	var respData interface{}
	json.Unmarshal(respBody, &respData)
	headers := make(map[string]interface{})
	for key, values := range resp.Header {
		if len(values) > 0 {
			headers[key] = values[0]
		}
	}
	if dataMap, ok := respData.(map[string]interface{}); ok {
		dataMap["_headers"] = headers
		result.Response = dataMap
		respData = dataMap
	} else {
		result.Response = map[string]interface{}{
			"_headers": headers,
			"_raw":     string(respBody),
		}
		respData = result.Response
	}

	// For mTLS steps: inject _client_cert info from the SVID this runner presented.
	// Scenarios use _client_cert.spiffe_id / _client_cert.trust_domain to assert
	// that the device presented a valid SVID (MARGO-DEV-MANAGEMENTINTERFACE-MIAF-001/2).
	if step.MTLS {
		if info := loadClientCertInfo(); info != nil {
			if dataMap, ok := respData.(map[string]interface{}); ok {
				dataMap["_client_cert"] = info
			}
		}
	}

	// Validate status code
	statusOK := resp.StatusCode == step.ExpectedStatus
	if !statusOK {
		for _, s := range step.AcceptedStatuses {
			if resp.StatusCode == s {
				statusOK = true
				break
			}
		}
	}
	if !statusOK {
		result.Status = "fail"
		result.Reason = fmt.Sprintf("Expected HTTP %d, got %d", step.ExpectedStatus, resp.StatusCode)
		return result
	}

	// Run validations
	for _, validation := range step.Validations {
		if !validationOperations[validation.Operation] {
			result.Status = "fail"
			result.Reason = fmt.Sprintf("unsupported validation operation: %q (field '%s')", validation.Operation, validation.Field)
			return result
		}
		if !validateResponse(respData, validation, ctx) {
			result.Status = "fail"
			result.Reason = fmt.Sprintf("Validation failed for field '%s': %s", validation.Field, validation.Operation)
			if validation.Value != nil {
				result.Reason += fmt.Sprintf(" %v (got %v)", validation.Value, extractJSONPath(respData, validation.Field))
			}
			return result
		}
	}

	// Manifest-verdict check: some requirements are about the CLIENT's decision
	// on a desired-state manifest. The suite owns that rule (it must not assume
	// the device implements it) and encodes it in evaluateManifest so a scenario
	// can assert it without a full device-agent.
	if step.ExpectManifestRejected || step.ExpectManifestAccepted {
		reason, violated := evaluateManifest(respData, ctx)
		switch {
		case step.ExpectManifestRejected && violated:
			fmt.Printf("    ✅ manifest correctly flagged as non-conformant: %s\n", reason)
		case step.ExpectManifestRejected:
			result.Status = "fail"
			result.Reason = "expect_manifest_rejected: manifest is spec-conformant, nothing for a client to reject"
			return result
		case step.ExpectManifestAccepted && violated:
			result.Status = "fail"
			result.Reason = "expect_manifest_accepted: a conformant client would reject this manifest: " + reason
			return result
		default:
			fmt.Printf("    ✅ manifest is conformant on every integrity-relevant check; a client MUST proceed\n")
		}
	}
	// Track the highest manifestVersion seen on an accepted manifest GET, so a
	// later non-increasing version can be detected (MI-010). Only GET responses
	// are real manifests — the test-control PUT echoes a version too.
	if step.Method == "GET" && !step.ExpectManifestRejected {
		if cur, ok := extractJSONPath(respData, "manifestVersion").(float64); ok {
			if prev, _ := ctx.Data[seenManifestVersionKey].(float64); cur > prev {
				ctx.Data[seenManifestVersionKey] = cur
			}
		}
	}

	// Extract context for next steps
	if len(step.ExtractContext) > 0 {
		for varName, jsonPath := range step.ExtractContext {
			value := extractJSONPath(respData, jsonPath)
			if value != nil {
				ctx.Data[varName] = value
				fmt.Printf("    📎 Captured %s = %v\n", varName, value)
				if varName == "clientId" {
					ctx.ClientID = value.(string)
				}
			}
		}
	}

	result.Status = "pass"
	return result
}

func resolveCertificateValue(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return value, nil
	}

	// Treat path-like values as cert files to be loaded.
	if strings.HasPrefix(trimmed, "./") || strings.HasPrefix(trimmed, "certs/") {
		cleanPath := filepath.Clean(trimmed)
		certData, err := os.ReadFile(cleanPath)
		if err != nil {
			return "", fmt.Errorf("failed to load certificate from %s: %w", cleanPath, err)
		}
		// Send the certificate as base64-encoded PEM — the "device-agent format"
		// a real WFM (Symphony) expects and stores; it rejects a raw PEM string
		// ("illegal base64 data at input byte 0") on the next signed request.
		// The mock accepts either (it tries base64 first, then raw PEM).
		return base64.StdEncoding.EncodeToString(certData), nil
	}

	return value, nil
}

// ensureCertificates checks that this runner's MIAF identity is in place. It
// never generates certificates: the SVIDs come from the MIS (Setup Identity).
func ensureCertificates() error {
	for _, fileName := range []string{"svid-cert.pem", "svid-key.pem", "svid-ca.pem"} {
		if _, err := os.Stat(filepath.Join(certDir, fileName)); err != nil {
			return fmt.Errorf("%s not found — run 'Setup Identity' first: %w", filepath.Join(certDir, fileName), err)
		}
	}
	return nil
}

// RFC 9421 client-side signing + TLS trust live in signing.go.

// ===== UTILITIES =====

func loadScenarios(filePath string) ([]TestScenario, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, err
	}

	var scenarios []TestScenario
	if err := json.Unmarshal(data, &scenarios); err != nil {
		return nil, err
	}

	return scenarios, nil
}

func waitForServer(timeout time.Duration) bool {
	client := tlsSkipClient()
	// Health endpoint is at the root, not under /v1alpha2/margo — derive
	// scheme+host from WFMServer (set via -url) rather than hardcoding
	// localhost, so this actually checks the server under test.
	healthURL := "https://localhost:3001/health"
	if parsed, err := url.Parse(WFMServer); err == nil && parsed.Host != "" {
		healthURL = parsed.Scheme + "://" + parsed.Host + "/health"
	}
	// A MIAF listener requires a client certificate for every connection, at
	// the TLS handshake itself — the plain client above can never reach it,
	// authenticated or not. If an SVID is present, fall back to presenting it
	// so readiness-probing a MIAF target doesn't spuriously time out.
	var mtls *http.Client
	if mc, mcErr := mtlsClient(""); mcErr == nil {
		mtls = mc
	}

	deadline := time.Now().Add(timeout)
	for {
		resp, err := client.Get(healthURL)
		if err == nil && resp.StatusCode == 200 {
			resp.Body.Close()
			return true
		}
		if resp != nil {
			resp.Body.Close()
		}
		if mtls != nil {
			if resp, err := mtls.Get(healthURL); err == nil {
				resp.Body.Close()
				if resp.StatusCode == 200 {
					return true
				}
			}
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func interpolateContext(endpoint string, ctx *TestContext) string {
	result := endpoint
	result = strings.ReplaceAll(result, "{clientId}", ctx.ClientID)
	for key, value := range ctx.Data {
		result = strings.ReplaceAll(result, "{"+key+"}", fmt.Sprintf("%v", value))
	}
	return result
}

func interpolateContextInObject(obj map[string]interface{}, ctx *TestContext) map[string]interface{} {
	result := make(map[string]interface{})
	for key, value := range obj {
		result[key] = interpolateValue(value, ctx)
	}
	return result
}

func interpolateValue(value interface{}, ctx *TestContext) interface{} {
	switch typed := value.(type) {
	case string:
		result := strings.ReplaceAll(typed, "{clientId}", ctx.ClientID)
		for ctxKey, ctxVal := range ctx.Data {
			result = strings.ReplaceAll(result, "{"+ctxKey+"}", fmt.Sprintf("%v", ctxVal))
		}
		return result
	case map[string]interface{}:
		return interpolateContextInObject(typed, ctx)
	case []interface{}:
		result := make([]interface{}, len(typed))
		for i, item := range typed {
			result[i] = interpolateValue(item, ctx)
		}
		return result
	default:
		return value
	}
}

// loadClientCertInfo reads this runner's own SVID cert (certDir/svid-cert.pem)
// and returns a map with spiffe_id and trust_domain, for injection as
// _client_cert in mTLS step responses. Returns nil when the cert cannot be read.
func loadClientCertInfo() map[string]interface{} {
	certPath := filepath.Join(certDir, "svid-cert.pem")
	data, err := os.ReadFile(certPath)
	if err != nil {
		return nil
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil
	}
	for _, uri := range cert.URIs {
		if uri.Scheme == "spiffe" {
			spiffeID := uri.String()
			trustDomain := uri.Host
			return map[string]interface{}{
				"spiffe_id":    spiffeID,
				"trust_domain": trustDomain,
			}
		}
	}
	return nil
}

func extractJSONPath(data interface{}, path string) interface{} {
	current := data
	for _, part := range strings.Split(path, ".") {
		switch typed := current.(type) {
		case map[string]interface{}:
			val, exists := typed[part]
			if !exists {
				for existingKey, existingValue := range typed {
					if strings.EqualFold(existingKey, part) {
						val = existingValue
						exists = true
						break
					}
				}
				if !exists {
					return nil
				}
			}
			current = val
		case []interface{}:
			index := -1
			if _, err := fmt.Sscanf(part, "%d", &index); err != nil || index < 0 || index >= len(typed) {
				return nil
			}
			current = typed[index]
		default:
			return nil
		}
	}
	return current
}

func interpolateHeaderValue(value string, ctx *TestContext) string {
	return interpolateValue(value, ctx).(string)
}

// Desired-state manifest rules (evaluateManifest, signedGET) live in manifest_rules.go.

// validationOperations is every operation a scenario file may use. The WFM
// runner (run_wfm_scenarios.js) accepts the same set. Anything else — a typo,
// an operation that does not exist — fails the step instead of passing.
var validationOperations = map[string]bool{
	"equals": true, "exists": true, "not_empty": true, "is_string": true, "is_number": true,
	"is_array": true, "is_object": true, "contains": true, "not_contains": true,
	"gte": true, "greater_than": true, "array_length_gte": true, "array_length_equals": true,
	"one_of": true, "matches_regex": true,
}

func validateResponse(data interface{}, validation StepValidation, ctx *TestContext) bool {
	value := extractJSONPath(data, validation.Field)
	if validation.Operation == "not_contains" {
		// Passes when the value is absent or does not include the substring.
		str, isStr := value.(string)
		unwanted, _ := validation.Value.(string)
		return value == nil || !isStr || !strings.Contains(str, interpolateHeaderValue(unwanted, ctx))
	}
	if value == nil {
		return false
	}

	expected := validation.Value
	if strValue, ok := validation.Value.(string); ok {
		expected = interpolateHeaderValue(strValue, ctx)
	}

	switch validation.Operation {
	case "equals":
		return value == expected
	case "exists":
		return value != nil
	case "not_empty":
		if str, ok := value.(string); ok {
			return str != ""
		}
		return value != nil
	case "is_string":
		_, ok := value.(string)
		return ok
	case "is_number":
		_, ok := value.(float64)
		return ok
	case "is_array":
		_, ok := value.([]interface{})
		return ok
	case "is_object":
		_, ok := value.(map[string]interface{})
		return ok
	case "contains":
		if str, ok := value.(string); ok {
			expectedStr, ok := expected.(string)
			if !ok {
				return false
			}
			return strings.Contains(str, expectedStr)
		}
		return false
	case "gte":
		// Numeric greater-than-or-equal: value >= expected
		val, okV := toFloat64(value)
		exp, okE := toFloat64(expected)
		return okV && okE && val >= exp
	case "greater_than":
		val, okV := toFloat64(value)
		exp, okE := toFloat64(expected)
		return okV && okE && val > exp
	case "array_length_gte", "array_length_equals":
		arr, okA := value.([]interface{})
		exp, okE := toFloat64(expected)
		if !okA || !okE {
			return false
		}
		if validation.Operation == "array_length_equals" {
			return float64(len(arr)) == exp
		}
		return float64(len(arr)) >= exp
	case "one_of":
		options, ok := validation.Value.([]interface{})
		if !ok {
			return false
		}
		for _, option := range options {
			if option == value {
				return true
			}
		}
		return false
	case "matches_regex":
		// The raw pattern, not the {context}-substituted one: a quantifier such
		// as {64} must not be mistaken for a context variable.
		pattern, ok := validation.Value.(string)
		if !ok {
			return false
		}
		re, err := regexp.Compile(pattern)
		return err == nil && re.MatchString(fmt.Sprint(value))
	default:
		return false
	}
}

func toFloat64(v interface{}) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

func saveResults(results []TestResult) {
	// Group by scenario
	scenarios := make(map[string][]TestResult)
	for _, result := range results {
		scenarios[result.ScenarioID] = append(scenarios[result.ScenarioID], result)
	}

	if err := os.MkdirAll("reports", 0755); err != nil {
		fmt.Printf("⚠ Could not create reports directory: %v\n", err)
		return
	}

	timestamp := time.Now().Format("2006-01-02T15-04-05-000Z07:00")
	filename := fmt.Sprintf("reports/conformance-report-%s.html", timestamp)

	report := generateHTMLReport(results)

	if err := os.WriteFile(filename, []byte(report), 0644); err != nil {
		fmt.Printf("⚠ Could not save report: %v\n", err)
		return
	}
	fmt.Printf("📊 Test report saved: %s\n", filename)
	if declarationConsoleLine != "" {
		fmt.Println(declarationConsoleLine)
	}
}

// mergeCRIds returns the sorted, de-duplicated union of the given CR-ID lists.
func mergeCRIds(lists ...[]string) []string {
	set := map[string]bool{}
	for _, l := range lists {
		for _, id := range l {
			if s := strings.TrimSpace(id); s != "" {
				set[s] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// crIDCoverage returns (verified, referenced): CR-IDs with at least one passing
// step and no failing step (the report's PASS rule), and CR-IDs cited by any step.
func crIDCoverage(results []TestResult) (verified, referenced []string) {
	v := map[string]bool{}
	ref := map[string]bool{}
	failed := map[string]bool{}
	for _, r := range results {
		for _, id := range r.CRIds {
			ref[id] = true
			switch reportState(r.Status) {
			case "pass":
				v[id] = true
			case "fail":
				failed[id] = true
			}
		}
	}
	for id := range failed {
		delete(v, id)
	}
	return sortedKeys(v), sortedKeys(ref)
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// htmlEscape mirrors the wfm-supplier report's escaping.
func htmlEscape(v string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
	return r.Replace(v)
}

// scenarioTally is a per-scenario pass/fail rollup for the report's summary table.
type scenarioTally struct {
	name                        string
	total, passed, faild, skipped int
}

// reportCSS is the stylesheet of the conformance report. It is the same text
// as REPORT_CSS in ctt-runner/wfm-supplier/scripts/run_wfm_scenarios.js.
const reportCSS = `
    @page { size: A4 landscape; margin: 12mm 12mm 20mm 12mm; } /* bottom: room for the signature stamp */
    body { font-family: Arial, sans-serif; margin: 24px; color: #1f2933; }
    h1 { font-size: 22px; margin-bottom: 4px; }
    h2 { font-size: 16px; margin: 24px 0 8px; }
    .meta { font-size: 13px; color: #555; margin-bottom: 18px; }
    .summary { margin-bottom: 10px; font-size: 15px; font-weight: bold; }
    .summary.all-pass { color: #166534; }
    .summary.has-fail { color: #b91c1c; }
    table { border-collapse: collapse; width: 100%; font-size: 13px; margin-bottom: 24px; }
    th, td { border: 1px solid #d7dde5; padding: 7px 9px; text-align: left; vertical-align: top; }
    th { background: #eef2f7; }
    td.wrap { overflow-wrap: anywhere; }
    /* Step Details: fixed column widths so all ten columns fit the page width in the PDF. */
    table.steps { table-layout: fixed; font-size: 11px; }
    table.steps th, table.steps td { padding: 5px 6px; }
    table.steps td { overflow-wrap: anywhere; }
    td.id, td.pass, td.fail, td.skip { white-space: nowrap; }
    /* Declared Requirements / Not Applicable: fixed widths; long requirement texts wrap. */
    table.decl { table-layout: fixed; font-size: 11px; }
    table.decl th, table.decl td { padding: 5px 6px; }
    table.decl td { overflow-wrap: anywhere; }
    table.decl td.pass, table.decl td.fail, table.decl td.skip, table.decl td.strength { white-space: normal; overflow-wrap: normal; }
    table.decl tr { break-inside: avoid; page-break-inside: avoid; }
    span.pass { color: #166534; font-weight: 700; } span.fail { color: #b91c1c; font-weight: 700; } span.skip { color: #6b7280; font-weight: 700; }
    td.pass { color: #166534; font-weight: 700; }
    td.fail, tr.fail td.reason { color: #b91c1c; font-weight: 700; }
    td.skip, tr.skip td.reason { color: #6b7280; font-weight: 700; }
    .version-warning { margin-bottom: 14px; padding: 10px 14px; border-radius: 4px; background: #dcfce7; color: #166534; border: 1px solid #86efac; font-size: 13px; font-weight: bold; }
  `

// reportState maps a step status to the report's row class.
func reportState(status string) string {
	switch status {
	case "pass":
		return "pass"
	case "skip":
		return "skip"
	}
	return "fail"
}

const noRequirementsNote = "The tests of this group carry no requirement IDs."

var reportWord = map[string]string{"pass": "PASS", "fail": "FAIL", "skip": "NOT RUN"}

// generateHTMLReport builds one self-contained HTML page (inline CSS, no
// external assets) summarizing a full test run. The template is shared with
// the wfm-supplier runner (writeReport in run_wfm_scenarios.js): same title,
// header fields, sections, columns, wording and CSS. Change both together.
// The CLI turns this HTML into the signed PDF (ctt-runner/reports/scripts/pdf_ops.sh).
//
// Sections: header (persona, group, versions, system under test, run time),
// result line, Requirements Coverage, Declared Requirements, Not Yet Tested,
// Not Applicable to a Device (declarations.go), Scenario Summary, Step Details.
// A requirement is FAIL when any step that cites it failed, PASS when at
// least one such step passed and none failed, NOT RUN when none of them ran.
func generateHTMLReport(results []TestResult) string {
	count := map[string]int{}
	for _, r := range results {
		count[reportState(r.Status)]++
	}

	// Per-scenario rollup, preserving first-seen order.
	var order []string
	tallies := map[string]*scenarioTally{}
	for _, r := range results {
		t := tallies[r.ScenarioID]
		if t == nil {
			t = &scenarioTally{name: r.ScenarioName}
			tallies[r.ScenarioID] = t
			order = append(order, r.ScenarioID)
		}
		t.total++
		switch reportState(r.Status) {
		case "pass":
			t.passed++
		case "skip":
			t.skipped++
		default:
			t.faild++
		}
	}

	// Requirement → state and the steps that cite it.
	reqState := map[string]string{}
	reqSteps := map[string][]string{}
	for _, r := range results {
		s := reportState(r.Status)
		for _, id := range r.CRIds {
			reqSteps[id] = append(reqSteps[id], r.StepID)
			switch {
			case s == "fail" || reqState[id] == "fail":
				reqState[id] = "fail"
			case s == "pass" || reqState[id] == "pass":
				reqState[id] = "pass"
			default:
				reqState[id] = "skip"
			}
		}
	}
	reqIDs := make([]string, 0, len(reqState))
	reqCount := map[string]int{}
	for id, s := range reqState {
		reqIDs = append(reqIDs, id)
		reqCount[s]++
	}
	sort.Strings(reqIDs)

	const persona = "Device Supplier"
	group := GroupName
	if group == "" {
		group = "unknown"
	}
	// The device is known only when an observe step saw its requests.
	sut := "no device identified in this run (mock WFM " + MIAFServer + ")"
	if ObservedDevice != "" {
		sut = "device " + ObservedDevice + " via mock WFM " + MIAFServer
	}

	var b strings.Builder
	fmt.Fprintf(&b, `<!doctype html>
<html>
<head>
  <meta charset="utf-8">
  <title>Margo Conformance Report — %s — %s</title>
  <style>%s</style>
</head>
<body>
  <h1>Margo Conformance Report</h1>
  <div class="meta">
    Persona: <strong>%s</strong> &nbsp;|&nbsp;
    Group: <strong>%s</strong> &nbsp;|&nbsp;
    Claimed App Version: <strong>%s</strong> &nbsp;|&nbsp;
    CTT Margo Version: <strong>%s</strong> &nbsp;|&nbsp;
    System under test: <strong>%s</strong> &nbsp;|&nbsp;
    Run: <strong>%s</strong>
  </div>
`, persona, htmlEscape(group), reportCSS, persona, htmlEscape(group), htmlEscape(ClaimedAppVersion),
		htmlEscape(CTTMargoVersion), htmlEscape(sut), time.Now().UTC().Format("2006-01-02T15:04:05Z"))

	if ClaimedAppVersion != "unknown" && ClaimedAppVersion != CTTMargoVersion {
		fmt.Fprintf(&b, `  <div class="version-warning">⚠ Version Mismatch: Claimed App Version (%s) differs from CTT Margo Version (%s)</div>
`, htmlEscape(ClaimedAppVersion), htmlEscape(CTTMargoVersion))
	}

	cls, icon := "all-pass", "✅"
	if count["fail"] != 0 {
		cls, icon = "has-fail", "❌"
	}
	fmt.Fprintf(&b, `  <div class="summary %s">%s %d passed, %d failed, %d not run, %d total</div>
`, cls, icon, count["pass"], count["fail"], count["skip"], len(results))

	// Requirements coverage
	b.WriteString("\n  <h2>Requirements Coverage</h2>\n")
	if len(reqIDs) == 0 {
		b.WriteString("  <div class=\"meta\">" + noRequirementsNote + "</div>\n")
	} else {
		fmt.Fprintf(&b, `  <div class="meta">%d of %d requirements passing &nbsp;|&nbsp; %d failing &nbsp;|&nbsp; %d not run</div>
  <table>
    <thead><tr><th>Requirement ID</th><th>Result</th><th>Checked by steps</th></tr></thead>
    <tbody>
`, reqCount["pass"], len(reqIDs), reqCount["fail"], reqCount["skip"])
		for _, id := range reqIDs {
			s := reqState[id]
			fmt.Fprintf(&b, "    <tr class=\"%s\"><td class=\"id\">%s</td><td class=\"%s\">%s</td><td class=\"wrap\">%s</td></tr>\n",
				s, htmlEscape(id), s, reportWord[s], htmlEscape(strings.Join(reqSteps[id], ", ")))
		}
		b.WriteString("    </tbody>\n  </table>\n")
	}

	// Declared Requirements, Not Yet Tested, Not Applicable to a Device.
	tested := map[string]bool{}
	for _, id := range reqIDs {
		tested[id] = true
	}
	b.WriteString(declarationSectionsHTML(tested))

	// Scenario summary
	b.WriteString(`
  <h2>Scenario Summary</h2>
  <table>
    <thead><tr><th>Scenario</th><th>Total</th><th>Passed</th><th>Failed</th><th>Not run</th></tr></thead>
    <tbody>
`)
	for _, id := range order {
		t := tallies[id]
		rowCls, failCls := "pass", ""
		if t.faild != 0 {
			rowCls, failCls = "fail", ` class="fail"`
		} else if t.skipped != 0 {
			rowCls = "skip"
		}
		fmt.Fprintf(&b, "    <tr class=\"%s\"><td>%s</td><td>%d</td><td>%d</td><td%s>%d</td><td>%d</td></tr>\n",
			rowCls, htmlEscape(t.name), t.total, t.passed, failCls, t.faild, t.skipped)
	}
	b.WriteString("    </tbody>\n  </table>\n")

	// Step details
	b.WriteString(`
  <h2>Step Details</h2>
  <table class="steps">
    <colgroup>
      <col style="width:10%"><col style="width:11%"><col style="width:14%"><col style="width:13%"><col style="width:6%">
      <col style="width:11.5%"><col style="width:6.5%"><col style="width:5.5%"><col style="width:7%"><col style="width:15.5%">
    </colgroup>
    <thead><tr>
      <th>Scenario</th><th>Step</th><th>Name</th><th>Requirement IDs</th>
      <th>Method</th><th>Endpoint</th><th>Expected</th><th>Actual</th><th>Result</th><th>Reason</th>
    </tr></thead>
    <tbody>
`)
	num := func(n int) string {
		if n == 0 {
			return ""
		}
		return fmt.Sprintf("%d", n)
	}
	for _, r := range results {
		s := reportState(r.Status)
		fmt.Fprintf(&b, `    <tr class="%s">
      <td>%s</td><td>%s</td><td>%s</td><td class="wrap">%s</td>
      <td>%s</td><td class="wrap">%s</td><td>%s</td><td>%s</td><td class="%s">%s</td><td class="reason">%s</td>
    </tr>
`, s, htmlEscape(r.ScenarioName), htmlEscape(r.StepID),
			htmlEscape(r.StepName), htmlEscape(strings.Join(r.CRIds, ", ")),
			htmlEscape(r.Method), htmlEscape(r.Endpoint), num(r.Expected), num(r.StatusCode), s, reportWord[s], htmlEscape(r.Reason))
	}
	b.WriteString("    </tbody>\n  </table>\n</body>\n</html>\n")

	return b.String()
}
