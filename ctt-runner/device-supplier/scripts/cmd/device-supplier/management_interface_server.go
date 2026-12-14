package main

// MIAF (mTLS/SPIFFE) listener for the device-supplier mock WFM — the Margo
// Management Interface as specified in workload-management-api-1.0.0-rc.3.
//
// The caller's identity comes only from its mTLS client certificate's SPIFFE
// ID. Every handler here rejects a request that is not authenticated by mTLS
// with a WFM Client X.509-SVID belonging to this WFM (spec: API Requirements
// and Security, WFM Identity Profile "Recognition by the WFM"), and every error
// is an RFC 9457 problem+json body with a registered Margo problem type.

import (
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
)

const DefaultMIAFPort = ":3003"

// miafClients holds MIAF-identified clients (keyed by SPIFFE ID) separately
// from the legacy `clients` map (keyed by onboarding-issued clientId) — the
// two flows never share an identity namespace, matching the spec: MIAF has
// no clientId concept at all.
var (
	miafClients   = make(map[string]ClientData)
	miafClientsMu sync.RWMutex

	// miafKnownDeviceIDs tracks which devices have already had capabilities
	// reported, keyed by miafDeviceKey(caller, deviceId). A deviceId is not a
	// global name — it identifies a device only within the scope of one WFM
	// Client — and one client can front several deviceIds, so "create (201) or
	// update (200)" and "device not found (404)" key on both.
	miafKnownDeviceIDs   = make(map[string]bool)
	miafKnownDeviceIDsMu sync.Mutex
)

func miafDeviceKey(spiffeID, deviceID string) string {
	return spiffeID + "|" + deviceID
}

// spiffeIDFromRequest extracts the caller's SPIFFE ID from its already
// chain-validated (tls.RequireAndVerifyClientCert) client certificate. The
// spec requires exactly one URI SAN on an SVID; a cert with zero or multiple
// is rejected here rather than trusting an ambiguous identity.
func spiffeIDFromRequest(r *http.Request) (string, error) {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return "", fmt.Errorf("no client certificate presented")
	}
	uris := r.TLS.PeerCertificates[0].URIs
	if len(uris) != 1 {
		return "", fmt.Errorf("SVID must carry exactly one URI SAN, got %d", len(uris))
	}
	if uris[0].Scheme != "spiffe" {
		return "", fmt.Errorf("URI SAN is not a spiffe:// URI: %s", uris[0].String())
	}
	return uris[0].String(), nil
}

// wfmSPIFFEID is this mock WFM's own identity, read from the URI SAN of the
// SVID it serves (MIAF_SERVER_CERT). Empty until the mTLS listener is configured.
var wfmSPIFFEID string

// recognizeWFMClient applies "Recognition by the WFM": the caller's SPIFFE ID
// must be exactly <this WFM's SPIFFE ID>/client/<wfm-client-id>.
func recognizeWFMClient(spiffeID string) error {
	if wfmSPIFFEID == "" {
		return fmt.Errorf("mTLS listener is not configured on this server")
	}
	clientID, ok := strings.CutPrefix(spiffeID, wfmSPIFFEID+"/client/")
	if !ok || clientID == "" || strings.Contains(clientID, "/") {
		return fmt.Errorf("SPIFFE ID %s is not a client of this WFM (expected %s/client/<wfm-client-id>)", spiffeID, wfmSPIFFEID)
	}
	return nil
}

// callerSPIFFEID returns the authenticated caller of a request that already
// passed requireSVID.
func callerSPIFFEID(r *http.Request) string {
	id, _ := spiffeIDFromRequest(r)
	return id
}

// requireSVID rejects any request that is not authenticated by mTLS with a
// recognized WFM Client X.509-SVID — including every request arriving on a
// listener that does not ask for a client certificate.
func requireSVID(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := spiffeIDFromRequest(r)
		if err == nil {
			err = recognizeWFMClient(id)
		}
		if err != nil {
			log.Printf("[MIAF] rejected %s %s from %s: %v", r.Method, r.URL.Path, r.RemoteAddr, err)
			respondProblem(w, r, 403, "not-authorized", "Not Authorized",
				"Management Interface requests must be authenticated by mTLS with a valid WFM Client X.509-SVID: "+err.Error())
			return
		}
		next(w, r)
	}
}

const problemTypeBase = "https://docs.margo.org/specification/problem-types#"

// respondProblem writes an RFC 9457 problem+json error. problemType is a
// fragment of the Margo problem-type registry, or "" for about:blank.
// "error" and errors[].rule_id are extension members (RFC 9457 §3.2) carrying
// the mock's own diagnostics. retryable/backoffStrategy follow the rc.3 retry
// semantics table: 429, 500 and 503 are retryable with exponential backoff,
// every other error is not retryable (backoffStrategy none).
func respondProblem(w http.ResponseWriter, r *http.Request, status int, problemType, title, detail string, errs ...ValidationError) {
	typeURI := "about:blank"
	if strings.HasPrefix(problemType, "https://") {
		typeURI = problemType // an absolute vendor type (vendorProblemTypeURI)
	} else if problemType != "" {
		typeURI = problemTypeBase + problemType
	}
	body := map[string]interface{}{
		"type":            typeURI,
		"title":           title,
		"status":          status,
		"detail":          detail,
		"instance":        r.URL.Path,
		"error":           detail,
		"retryable":       false,
		"backoffStrategy": "none",
	}
	if status == 429 || status == 500 || status == 503 {
		body["retryable"], body["backoffStrategy"] = true, "exponential"
	}
	reasons := detail
	if len(errs) > 0 {
		fieldErrors := make([]map[string]string, 0, len(errs))
		for _, e := range errs {
			fieldErrors = append(fieldErrors, map[string]string{"field": e.Field, "message": e.Error, "rule_id": e.RuleID})
			reasons += " | " + e.RuleID + ": " + e.Error
		}
		body["errors"] = fieldErrors
	}
	log.Printf("[MIAF] answered %d %s — %s", status, title, reasons)
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

// respondValidationProblem reports request-body validation failures: 422
// semantic-error, or 400 invalid-request where assertions.json says so.
func respondValidationProblem(w http.ResponseWriter, r *http.Request, endpointKey string, errs []ValidationError) {
	status, _ := validationErrorResponse(endpointKey, errs)
	if status == 400 {
		respondProblem(w, r, 400, "invalid-request", "Invalid Request", errs[0].Error, errs...)
		return
	}
	respondProblem(w, r, 422, "semantic-error", "Semantic Error", "Request body includes a semantic error.", errs...)
}

func respondMalformedBody(w http.ResponseWriter, r *http.Request, detail string) {
	respondProblem(w, r, 400, "invalid-request", "Invalid Request", detail)
}

// wfmClientID is the <wfm-client-id> segment of a WFM Client SPIFFE ID.
func wfmClientID(spiffeID string) string {
	return spiffeID[strings.LastIndex(spiffeID, "/")+1:]
}

// MIAFClientsFile keeps each client's desired state (deployments, manifest
// version, device) across restarts of the mock WFM. A device keeps the
// manifest version it adopted across its own restarts (MARGO-DEV-MGMT-043);
// a mock WFM that started again from version 1 would only serve manifests the
// device must reject. A WFM never lowers the version, so neither does the mock.
const MIAFClientsFile = "./data/miaf-clients.json"

// loadMIAFClients restores the saved clients. A negative fixture is not
// restored: after a restart the mock serves conformant content again.
func loadMIAFClients() error {
	data, err := os.ReadFile(MIAFClientsFile)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	loaded := map[string]ClientData{}
	if err := json.Unmarshal(data, &loaded); err != nil {
		return err
	}
	miafClientsMu.Lock()
	defer miafClientsMu.Unlock()
	for id, c := range loaded {
		c.NegativeFixture = FixtureNone
		miafClients[id] = c
	}
	log.Printf("[MIAF] restored %d client(s) from %s", len(loaded), MIAFClientsFile)
	return nil
}

// saveMIAFClientsLocked writes the clients to MIAFClientsFile; the caller
// holds miafClientsMu.
func saveMIAFClientsLocked() {
	data, err := json.MarshalIndent(miafClients, "", "  ")
	if err == nil {
		err = os.WriteFile(MIAFClientsFile, data, 0644)
	}
	if err != nil {
		log.Printf("[MIAF] ⚠ could not save clients to %s: %v", MIAFClientsFile, err)
	}
}

// newMIAFClient is a client's starting state. Its deployments are assigned to
// deviceID — the device it is reporting capabilities for on first contact, or
// its wfm-client-id when its first request names no device. The assignment
// never changes afterwards, which keeps every served digest stable.
func newMIAFClient(spiffeID, deviceID string) ClientData {
	if deviceID == "" {
		deviceID = wfmClientID(spiffeID)
	}
	return ClientData{ID: spiffeID, OnboardedAt: time.Now(), DeviceID: deviceID}
}

// getOrCreateMIAFClient auto-provisions a client record on its first
// authenticated request: MIAF has no onboarding call, so a recognized mTLS
// connection is what admits the client. A new client starts with the default
// deployment assigned, at manifestVersion 1.
func getOrCreateMIAFClient(spiffeID, deviceID string) ClientData {
	miafClientsMu.Lock()
	defer miafClientsMu.Unlock()
	client, exists := miafClients[spiffeID]
	if !exists {
		client = newMIAFClient(spiffeID, deviceID)
		client.DeploymentsData = []string{defaultDeploymentID}
		client.ManifestVersion = 1
		miafClients[spiffeID] = client
		saveMIAFClientsLocked()
		mu.Lock()
		ensureDefaultDeployment(spiffeID)
		mu.Unlock()
	}
	return client
}

// buildStateManifestMIAF builds the State Manifest for a client whose
// deployments are assigned to deviceID.
func buildStateManifestMIAF(deviceID string, deploymentIDs []string, manifestVersion int, baseURL string) (map[string]interface{}, string, error) {
	refs := make([]interface{}, 0, len(deploymentIDs))
	bundle := interface{}(nil)

	if len(deploymentIDs) > 0 {
		bundleBytes, err := buildBundleArchive(deviceID, deploymentIDs, baseURL)
		if err != nil {
			return nil, "", err
		}
		bundleDigest := sha256Hex(bundleBytes)
		bundle = map[string]interface{}{
			"mediaType": "application/vnd.margo.bundle.v1+tar+gzip",
			"digest":    "sha256:" + bundleDigest,
			"sizeBytes": len(bundleBytes),
			"url":       fmt.Sprintf("/api/v1/bundles/sha256:%s", bundleDigest),
		}
		for _, deploymentID := range deploymentIDs {
			yamlBytes := buildDeploymentYAML(deviceID, deploymentID, baseURL)
			deploymentDigest := sha256Hex(yamlBytes)
			refs = append(refs, map[string]interface{}{
				"deploymentId": deploymentID,
				"digest":       "sha256:" + deploymentDigest,
				"sizeBytes":    len(yamlBytes),
				"url":          fmt.Sprintf("/api/v1/deployments/%s/sha256:%s", deploymentID, deploymentDigest),
			})
		}
	}

	manifest := map[string]interface{}{
		"manifestVersion": manifestVersion,
		"bundle":          bundle,
		"deployments":     refs,
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return nil, "", err
	}
	return manifest, sha256Hex(manifestBytes), nil
}

// PUT /v1alpha2/margo/api/v1/capabilities/{deviceId}
func handleMIAFPutCapabilities(w http.ResponseWriter, r *http.Request) {
	deviceID := mux.Vars(r)["deviceId"]
	spiffeID := callerSPIFFEID(r)

	// A see-thru gateway reports itself before any child: a child whose parent
	// was not reported yet is rejected with 404, as the WFM must.
	if i := strings.LastIndex(deviceID, "/"); i > 0 {
		miafKnownDeviceIDsMu.Lock()
		parentKnown := miafKnownDeviceIDs[miafDeviceKey(spiffeID, deviceID[:i])]
		miafKnownDeviceIDsMu.Unlock()
		if !parentKnown {
			respondProblem(w, r, 404, "gateway-not-found", "Gateway Not Found",
				"The parent device "+deviceID[:i]+" has not reported its capabilities yet.")
			return
		}
	}

	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		respondMalformedBody(w, r, "Invalid request body")
		return
	}
	defer r.Body.Close()

	var body map[string]interface{}
	if err := json.Unmarshal(bodyBytes, &body); err != nil {
		respondMalformedBody(w, r, "Invalid JSON body")
		return
	}

	// Reuses the same data-driven validation as the legacy endpoint — the
	// capabilities body shape didn't change under MIAF, only how the caller
	// is identified.
	errors := validateRequest("PUT_capabilities", body)
	if len(errors) > 0 {
		respondValidationProblem(w, r, "PUT_capabilities", errors)
		return
	}

	client := getOrCreateMIAFClient(spiffeID, deviceID)
	client.Capabilities = body
	miafClientsMu.Lock()
	miafClients[spiffeID] = client
	saveMIAFClientsLocked()
	miafClientsMu.Unlock()

	miafKnownDeviceIDsMu.Lock()
	wasKnown := miafKnownDeviceIDs[miafDeviceKey(spiffeID, deviceID)]
	miafKnownDeviceIDs[miafDeviceKey(spiffeID, deviceID)] = true
	miafKnownDeviceIDsMu.Unlock()

	log.Printf("[MIAF/Capabilities] accepted for %s (deviceId=%s)", spiffeID, deviceID)
	// Status code distinguishes create (201) vs update (200) per spec (Part 5.4);
	// the body's "status" message stays constant so callers don't need to branch
	// on it — same convention as the legacy handler's single always-201 message.
	if wasKnown {
		respondJSON(w, 200, map[string]string{"status": "capabilities_received"})
	} else {
		respondJSON(w, 201, map[string]string{"status": "capabilities_received"})
	}
}

// DELETE /v1alpha2/margo/api/v1/capabilities/{deviceId}
func handleMIAFDeleteCapabilities(w http.ResponseWriter, r *http.Request) {
	key := miafDeviceKey(callerSPIFFEID(r), mux.Vars(r)["deviceId"])
	miafKnownDeviceIDsMu.Lock()
	exists := miafKnownDeviceIDs[key]
	delete(miafKnownDeviceIDs, key)
	miafKnownDeviceIDsMu.Unlock()
	if !exists {
		respondProblem(w, r, 404, "device-not-found", "Device Not Found", "No device with the given deviceId was found for the client.")
		return
	}
	w.WriteHeader(204)
}

// GET /v1alpha2/margo/api/v1/deployments
func handleMIAFGetDeployments(w http.ResponseWriter, r *http.Request) {
	if serveFault(w, r, "deployments", "") {
		return
	}
	spiffeID := callerSPIFFEID(r)
	if !acceptsManifest(r.Header.Get("Accept")) {
		respondProblem(w, r, 406, "server-cannot-generate-response", "Server Cannot Generate Response",
			"Supported manifest format: application/vnd.margo.manifest.v1+json")
		return
	}

	client := getOrCreateMIAFClient(spiffeID, "")
	manifestVersion := client.ManifestVersion
	if manifestVersion == 0 {
		manifestVersion = 1
	}
	manifest, _, err := buildStateManifestMIAF(client.DeviceID, client.DeploymentsData, manifestVersion, requestBaseURL(r))
	if err != nil {
		respondProblem(w, r, 500, "", "Internal Server Error", "Failed to build deployment manifest")
		return
	}

	if client.NegativeFixture != FixtureNone {
		manifest = applyNegativeFixture(manifest, client.NegativeFixture)
	}
	recordServedVersion(spiffeID, manifest)

	// The ETag is the digest ("sha256:<hex>") of the exact bytes sent as the body.
	body, err := json.Marshal(manifest)
	if err != nil {
		respondProblem(w, r, 500, "", "Internal Server Error", "Failed to serialize deployment manifest")
		return
	}
	etag := "sha256:" + sha256Hex(body)

	if normalizeETag(r.Header.Get("If-None-Match")) == etag {
		w.Header().Set("ETag", quoteETag(etag))
		w.Header().Set("Cache-Control", "private")
		w.WriteHeader(304)
		return
	}

	w.Header().Set("Content-Type", "application/vnd.margo.manifest.v1+json")
	w.Header().Set("ETag", quoteETag(etag))
	w.Header().Set("Cache-Control", "private")
	w.WriteHeader(200)
	w.Write(body)
}

// GET /v1alpha2/margo/api/v1/bundles/{digest}
func handleMIAFGetBundle(w http.ResponseWriter, r *http.Request) {
	spiffeID := callerSPIFFEID(r)
	digest := mux.Vars(r)["digest"]
	client := getOrCreateMIAFClient(spiffeID, "")

	bundleBytes, err := buildBundleArchive(client.DeviceID, client.DeploymentsData, requestBaseURL(r))
	if err != nil {
		respondProblem(w, r, 500, "", "Internal Server Error", "Failed to build deployment bundle")
		return
	}
	expectedDigest := sha256Hex(bundleBytes)
	if strings.TrimPrefix(digest, "sha256:") != expectedDigest || client.NegativeFixture == FixtureContentNotFound {
		respondProblem(w, r, 404, "invalid-bundle", "Invalid Bundle", fmt.Sprintf("Bundle not found for digest: %s", digest))
		return
	}
	// The fixtures that change the served bytes always send them (a 200 is always allowed).
	if normalizeETag(r.Header.Get("If-None-Match")) == digest && client.NegativeFixture != FixtureBundleContentTampered && client.NegativeFixture != FixtureGzipContentEncoding {
		w.Header().Set("ETag", quoteETag(digest))
		w.WriteHeader(304)
		return
	}
	if client.NegativeFixture == FixtureBundleContentTampered {
		bundleBytes = tamper(bundleBytes)
	}
	if client.NegativeFixture == FixtureGzipContentEncoding && acceptsGzip(r.Header.Get("Accept-Encoding")) {
		bundleBytes = gzipBytes(bundleBytes)
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Vary", "Accept-Encoding")
	}
	w.Header().Set("Content-Type", "application/vnd.margo.bundle.v1+tar+gzip")
	w.Header().Set("ETag", quoteETag(digest))
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.WriteHeader(200)
	w.Write(bundleBytes)
}

// GET /v1alpha2/margo/api/v1/deployments/{deploymentId}/{digest}
func handleMIAFGetDeploymentManifest(w http.ResponseWriter, r *http.Request) {
	spiffeID := callerSPIFFEID(r)
	vars := mux.Vars(r)
	deploymentID, digest := vars["deploymentId"], vars["digest"]
	client := getOrCreateMIAFClient(spiffeID, "")

	found := false
	for _, id := range client.DeploymentsData {
		if id == deploymentID {
			found = true
			break
		}
	}
	if !found {
		respondProblem(w, r, 404, "deployment-not-found", "Deployment Not Found", fmt.Sprintf("Deployment not found: %s", deploymentID))
		return
	}

	yamlBytes := buildDeploymentYAML(client.DeviceID, deploymentID, requestBaseURL(r))
	expectedDigest := sha256Hex(yamlBytes)
	if strings.TrimPrefix(digest, "sha256:") != expectedDigest || client.NegativeFixture == FixtureContentNotFound {
		respondProblem(w, r, 404, "deployment-not-found", "Deployment Not Found", fmt.Sprintf("Deployment not found for digest: %s", digest))
		return
	}
	// The fixtures that change the served bytes always send them (a 200 is always allowed).
	if normalizeETag(r.Header.Get("If-None-Match")) == digest && client.NegativeFixture != FixtureDeploymentContentTampered && client.NegativeFixture != FixtureGzipContentEncoding {
		w.Header().Set("ETag", quoteETag(digest))
		w.WriteHeader(304)
		return
	}
	if client.NegativeFixture == FixtureDeploymentContentTampered {
		yamlBytes = tamper(yamlBytes)
	}
	if client.NegativeFixture == FixtureGzipContentEncoding && acceptsGzip(r.Header.Get("Accept-Encoding")) {
		yamlBytes = gzipBytes(yamlBytes)
		w.Header().Set("Content-Encoding", "gzip")
	}
	w.Header().Set("Content-Type", "application/yaml")
	w.Header().Set("ETag", quoteETag(digest))
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.Header().Set("Vary", "Accept-Encoding")
	w.WriteHeader(200)
	w.Write(yamlBytes)
}

// POST /v1alpha2/margo/api/v1/deployments/{deploymentId}/status
func handleMIAFPostStatus(w http.ResponseWriter, r *http.Request) {
	spiffeID := callerSPIFFEID(r)
	deploymentID := mux.Vars(r)["deploymentId"]
	if serveFault(w, r, "status", deploymentID) {
		return
	}

	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		respondMalformedBody(w, r, "Invalid request body")
		return
	}
	defer r.Body.Close()

	var body map[string]interface{}
	if err := json.Unmarshal(bodyBytes, &body); err != nil {
		respondMalformedBody(w, r, "Invalid JSON body")
		return
	}

	if bodyDeploymentID, ok := getFieldValue(body, "deploymentId"); ok {
		if s, ok := bodyDeploymentID.(string); !ok || s != deploymentID {
			respondProblem(w, r, 422, "semantic-error", "Semantic Error", "Request body includes a semantic error.",
				ValidationError{RuleID: "status-path-001", Error: "deploymentId in body must match deploymentId in path", Field: "deploymentId"})
			return
		}
	}

	errors := validateRequest("POST_status", body)
	if len(errors) > 0 {
		respondValidationProblem(w, r, "POST_status", errors)
		return
	}

	mu.Lock()
	key := deploymentKey(spiffeID, deploymentID)
	deployment, exists := deployments[key]
	if !exists {
		deployment = DeploymentData{ID: deploymentID, ClientID: spiffeID}
	}
	deployment.StatusHistory = append(deployment.StatusHistory, body)
	deployments[key] = deployment
	mu.Unlock()

	log.Printf("[MIAF/Status] update for deployment %s from %s", deploymentID, spiffeID)
	respondJSON(w, 200, map[string]string{"acknowledgement": "received"})
}

// PUT /v1alpha2/margo/api/v1/test/deployments — MIAF equivalent of
// handleTestSetDeployments (main.go), keyed by SPIFFE ID instead of clientId.
// NOT part of the Margo spec: lets the suite's own self-tests (device-mi008,
// -mi006, -mi019, -mi010, -mi025/026) arm a negative fixture or script a
// desired-state timeline against a real device-agent under mTLS, exactly the
// way the legacy test-control endpoint does for RFC 9421 clients.
func handleMIAFTestSetDeployments(w http.ResponseWriter, r *http.Request) {
	// The desired state is set for the caller, or — when testing a real device —
	// for the client named in ?client=<SPIFFE ID> (it must be a client of this WFM).
	spiffeID := callerSPIFFEID(r)
	if target := r.URL.Query().Get("client"); target != "" {
		if err := recognizeWFMClient(target); err != nil {
			respondMalformedBody(w, r, "client: "+err.Error())
			return
		}
		spiffeID = target
	}

	var body struct {
		DeploymentIDs        []string        `json:"deploymentIds"`
		NegativeFixture      NegativeFixture `json:"negativeFixture,omitempty"`
		ResetManifestVersion bool            `json:"resetManifestVersion,omitempty"`
	}
	if decErr := json.NewDecoder(r.Body).Decode(&body); decErr != nil {
		respondMalformedBody(w, r, `Invalid JSON body: expected {"deploymentIds": [...], "negativeFixture"?: "<name>", "resetManifestVersion"?: true}`)
		return
	}
	if !isKnownFixture(body.NegativeFixture) {
		respondMalformedBody(w, r, fmt.Sprintf("Unknown negativeFixture: %q (see negative_fixtures.go)", body.NegativeFixture))
		return
	}
	newIDs := body.DeploymentIDs
	if newIDs == nil {
		newIDs = []string{}
	}

	miafClientsMu.Lock()
	client := miafClients[spiffeID]
	if client.ID == "" {
		client = newMIAFClient(spiffeID, "")
	}
	if needsCPUEntries(newIDs) {
		var newly []string
		for _, id := range newIDs {
			if !containsString(client.DeploymentsData, id) || client.ManifestVersion == 0 || body.ResetManifestVersion {
				newly = append(newly, id)
			}
		}
		if !assignCPURequirements(client.DeviceID, client.Capabilities, newly) {
			miafClientsMu.Unlock()
			respondProblem(w, r, 409, "", "Conflict", "The device reported fewer than two cpus entries in its capabilities, so cores from separate entries cannot be summed (MARGO-DEV-MGMT-037 cannot be judged).")
			return
		}
	}
	if client.ManifestVersion == 0 || body.ResetManifestVersion {
		// resetManifestVersion is not part of the Margo spec — it exists only
		// so a scenario that (like the pre-MIAF flow's own dedicated onboarded
		// client) needs a known, isolated starting point can establish one
		// itself, regardless of what earlier scenarios did to this suite's
		// single shared identity under MIAF (which has no per-run onboarding
		// to naturally reset state at).
		// Always set to 2: 1 (base) + 1 (for the deployment change), so callers
		// get a deterministic starting version regardless of prior state.
		client.ManifestVersion = 2
		client.DeploymentsData = newIDs
		for _, id := range newIDs {
			ensureDeployment(spiffeID, id)
			resetProbeFacts(id)
		}
	} else if !stringSetsEqual(client.DeploymentsData, newIDs) {
		for _, id := range newIDs {
			if !containsString(client.DeploymentsData, id) {
				resetProbeFacts(id) // newly assigned: its wait timeline starts now
			}
		}
		client.ManifestVersion++
		client.DeploymentsData = newIDs
		for _, id := range newIDs {
			ensureDeployment(spiffeID, id)
		}
	}
	client.NegativeFixture = body.NegativeFixture
	assignGatewayTargets(spiffeID, client.DeviceID, newIDs)
	miafClients[spiffeID] = client
	saveMIAFClientsLocked()
	version := client.ManifestVersion
	miafClientsMu.Unlock()

	log.Printf("[MIAF/TestControl] %s desired state set to %v (manifestVersion=%d, negativeFixture=%q)", spiffeID, newIDs, version, body.NegativeFixture)

	respondJSON(w, 200, map[string]interface{}{
		"deployments":     newIDs,
		"manifestVersion": version,
		"negativeFixture": body.NegativeFixture,
	})
}

// loadWFMSPIFFEID reads this WFM's own identity from the SVID it serves: the
// certificate must carry exactly one URI SAN of the form
// spiffe://<trust-domain>/margo/wfm/<wfm-id>.
func loadWFMSPIFFEID(certFile, keyFile string) (string, error) {
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return "", err
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return "", err
	}
	if len(leaf.URIs) != 1 || leaf.URIs[0].Scheme != "spiffe" {
		return "", fmt.Errorf("%s is not an X.509-SVID: it must carry exactly one spiffe:// URI SAN", certFile)
	}
	id := leaf.URIs[0].String()
	parts := strings.Split(strings.TrimPrefix(leaf.URIs[0].Path, "/"), "/")
	if len(parts) != 3 || parts[0] != "margo" || parts[1] != "wfm" || parts[2] == "" {
		return "", fmt.Errorf("%s carries %s, which is not a WFM identity (expected spiffe://<trust-domain>/margo/wfm/<wfm-id>)", certFile, id)
	}
	return id, nil
}

// miafHTTPServer: the mTLS listener, so a test window can close idle
// connections (closeIdleMIAFConnections).
var miafHTTPServer *http.Server

// closeIdleMIAFConnections closes the idle keep-alive connections, so the
// device's next request makes a new handshake and meets the identity the mock
// WFM presents now.
func closeIdleMIAFConnections() {
	if miafHTTPServer != nil {
		miafHTTPServer.SetKeepAlivesEnabled(false) // closes idle connections
		miafHTTPServer.SetKeepAlivesEnabled(true)
	}
}

// sessionHooks makes the session tickets of a connection carry the notAfter of
// the WFM SVID that authenticated its full handshake, and makes a resumed
// connection take that value over (tls-requirements: limits are measured from
// the full handshake, not from a resumption).
func sessionHooks(cfg *tls.Config, addr string) {
	const tag = "ctt-auth-notafter:"
	cfg.WrapSession = func(cs tls.ConnectionState, ss *tls.SessionState) ([]byte, error) {
		if v, ok := authNotAfter.Load(addr); ok {
			ss.Extra = append(ss.Extra, []byte(tag+v.(time.Time).UTC().Format(time.RFC3339Nano)))
		}
		return cfg.EncryptTicket(cs, ss)
	}
	cfg.UnwrapSession = func(identity []byte, cs tls.ConnectionState) (*tls.SessionState, error) {
		ss, err := cfg.DecryptTicket(identity, cs)
		if err == nil && ss != nil {
			for _, e := range ss.Extra {
				if t, perr := time.Parse(time.RFC3339Nano, strings.TrimPrefix(string(e), tag)); perr == nil && strings.HasPrefix(string(e), tag) {
					authNotAfter.Store(addr, t)
				}
			}
		}
		return ss, err
	}
}

// startMIAFServer registers the Management Interface routes and starts the
// mTLS listener (port 3003) that serves them. The router is shared with the
// plain-TLS port, where requireSVID turns every one of these routes into a 403.
func startMIAFServer(router *mux.Router) {
	// Unknown paths: about:blank 404 with the standard status phrase (rc.3
	// problem-types), instead of the router's plain-text "404 page not found".
	router.NotFoundHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		respondProblem(w, r, 404, "", "Not Found", fmt.Sprintf("No resource exists at %s.", r.URL.Path))
	})
	// {deviceId} is {id}[/{id}...]: a see-thru gateway reports each child as gateway/child.
	router.HandleFunc("/v1alpha2/margo/api/v1/capabilities/{deviceId:.+}", requireSVID(handleMIAFPutCapabilities)).Methods("PUT")
	router.HandleFunc("/v1alpha2/margo/api/v1/capabilities/{deviceId:.+}", requireSVID(handleMIAFDeleteCapabilities)).Methods("DELETE")
	router.HandleFunc("/v1alpha2/margo/api/v1/deployments", requireSVID(handleMIAFGetDeployments)).Methods("GET")
	router.HandleFunc("/v1alpha2/margo/api/v1/bundles/{digest}", requireSVID(handleMIAFGetBundle)).Methods("GET")
	router.HandleFunc("/v1alpha2/margo/api/v1/deployments/{deploymentId}/{digest}", requireSVID(handleMIAFGetDeploymentManifest)).Methods("GET")
	router.HandleFunc("/v1alpha2/margo/api/v1/deployments/{deploymentId}/status", requireSVID(handleMIAFPostStatus)).Methods("POST")
	router.HandleFunc("/v1alpha2/margo/api/v1/test/deployments", requireSVID(handleMIAFTestSetDeployments)).Methods("PUT")
	router.HandleFunc("/v1alpha2/margo/api/v1/test/requests", requireSVID(handleTestRequests)).Methods("GET")
	router.HandleFunc("/v1alpha2/margo/api/v1/test/server-identity", requireSVID(handleTestServerIdentity)).Methods("PUT")
	router.HandleFunc("/v1alpha2/margo/api/v1/test/fault", requireSVID(handleTestFault)).Methods("PUT")
	router.HandleFunc("/v1alpha2/margo/api/v1/test/poll-rate", requireSVID(handleTestPollRate)).Methods("PUT")
	router.HandleFunc("/v1alpha2/margo/api/v1/test/port-443", requireSVID(handleTestPort443)).Methods("GET")
	router.HandleFunc("/v1alpha2/margo/api/v1/test/mis", requireSVID(handleTestMIS)).Methods("PUT")

	certFile := os.Getenv("MIAF_SERVER_CERT")
	keyFile := os.Getenv("MIAF_SERVER_KEY")
	caFile := os.Getenv("MIAF_TRUST_CA")
	if certFile == "" || keyFile == "" || caFile == "" {
		log.Printf("[MIAF] mTLS listener disabled — set MIAF_SERVER_CERT, MIAF_SERVER_KEY and MIAF_TRUST_CA. Management Interface requests will be rejected until it is enabled.")
		return
	}

	id, err := loadWFMSPIFFEID(certFile, keyFile)
	if err != nil {
		log.Fatalf("[MIAF] cannot use the WFM SVID: %v", err)
	}
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		log.Fatalf("[MIAF] cannot read trust CA %s: %v", caFile, err)
	}
	caPool := x509.NewCertPool()
	if !caPool.AppendCertsFromPEM(caPEM) {
		log.Fatalf("[MIAF] no valid certificates in trust CA %s", caFile)
	}
	wfmSPIFFEID = id
	wfmPair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		log.Fatalf("[MIAF] cannot load the WFM SVID: %v", err)
	}
	if leaf, err := x509.ParseCertificate(wfmPair.Certificate[0]); err == nil {
		wfmCertKey, _, _ = describeKey(leaf)
		wfmCertSigAlg = leaf.SignatureAlgorithm.String()
		wfmCertNotAfter = leaf.NotAfter
	}

	port := os.Getenv("MIAF_PORT")
	if port == "" {
		port = DefaultMIAFPort
	}

	tlsConfig := &tls.Config{
		// The test windows clone this config, so it carries the SVID itself.
		Certificates: []tls.Certificate{wfmPair},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    caPool,
		MinVersion:   tls.VersionTLS12, // TLS 1.3 default per spec; negotiated automatically, 1.2 allowed as fallback
		// Recognition by the WFM: reject the connection itself when the chain-valid
		// SVID is not one of this WFM's clients.
		VerifyPeerCertificate: func(_ [][]byte, chains [][]*x509.Certificate) error {
			if len(chains) == 0 || len(chains[0]) == 0 {
				return fmt.Errorf("no verified client certificate")
			}
			uris := chains[0][0].URIs
			if len(uris) != 1 || uris[0].Scheme != "spiffe" {
				return fmt.Errorf("client certificate must carry exactly one spiffe:// URI SAN")
			}
			return recognizeWFMClient(uris[0].String())
		},
	}
	// For the "untrusted WFM" test the listener can present, for a limited time,
	// a certificate with this WFM's SPIFFE ID that the MIS did not issue.
	// The TLS-version tests offer, for a limited time, only TLS 1.0/1.1, or only
	// TLS 1.2 with RC4 cipher suites (RFC 9325 forbids both).
	tlsConfig.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		addr := hello.Conn.RemoteAddr().String()
		recordOffer(addr, hello.SupportedVersions)
		connStart.Store(addr, time.Now())
		cfg := tlsConfig.Clone()
		cfg.GetConfigForClient = nil
		sw := activeSVIDWindow()
		switch {
		case isLoopback(addr):
			// The runner (on this host, over localhost) reads the journal and arms
			// the windows during them: the test windows are for the device only.
			connIdentity.Delete(addr)
			authNotAfter.Store(addr, wfmCertNotAfter)
			sessionHooks(cfg, addr)
			return cfg, nil
		case untrustedIdentityActive():
			cert, err := untrustedServerCertificate(wfmSPIFFEID)
			if err != nil {
				return nil, err
			}
			cfg.Certificates = []tls.Certificate{cert}
			connIdentity.Store(addr, "untrusted")
		case sw != nil:
			cfg.Certificates = []tls.Certificate{*sw.cert}
			connIdentity.Store(addr, sw.name)
			authNotAfter.Store(addr, sw.cert.Leaf.NotAfter)
			sessionHooks(cfg, addr)
		case legacyTLSActive():
			cfg.MinVersion, cfg.MaxVersion = tls.VersionTLS10, tls.VersionTLS11
			connIdentity.Store(addr, "legacy-tls")
		case rc4Active():
			cfg.MinVersion, cfg.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
			cfg.CipherSuites = []uint16{tls.TLS_ECDHE_ECDSA_WITH_RC4_128_SHA, tls.TLS_ECDHE_RSA_WITH_RC4_128_SHA, tls.TLS_RSA_WITH_RC4_128_SHA}
			connIdentity.Store(addr, "rc4")
		default:
			connIdentity.Delete(addr)
			authNotAfter.Store(addr, wfmCertNotAfter)
			sessionHooks(cfg, addr)
		}
		if (sw != nil && sw.gen != nil) || misFullHandshakes() {
			// No resumption: the device must validate the certificate presented now.
			cfg.SessionTicketsDisabled = true
		}
		return cfg, nil
	}
	// The client handshake secrets let the journal read the client's
	// CertificateVerify signature scheme (sigscheme.go); clones inherit this.
	tlsConfig.KeyLogWriter = keyLogRecorder{}
	// Explicit ticket keys: the per-connection configs above share them, so a
	// session ticket issued on one connection resumes on another.
	var ticketKey [32]byte
	rand.Read(ticketKey[:])
	tlsConfig.SetSessionTicketKeys([][32]byte{ticketKey})
	server := &http.Server{Addr: port, Handler: router, TLSConfig: tlsConfig,
		ErrorLog: log.New(handshakeErrorRecorder{}, "", log.LstdFlags)}
	miafHTTPServer = server
	startMockMIS(caPEM, id) // mock MIS for the device's trust material (mis.go)

	go func() {
		log.Printf("🔐 MIAF (mTLS) listener on https://localhost%s as %s", port, wfmSPIFFEID)
		// Same as ListenAndServeTLS, with the client's first bytes kept (sigscheme.go).
		ln, err := net.Listen("tcp", port)
		if err != nil {
			log.Fatalf("[MIAF] listener stopped: %v", err)
		}
		if err := server.ServeTLS(capturingListener{ln}, certFile, keyFile); err != nil && err != http.ErrServerClosed {
			log.Fatalf("[MIAF] listener stopped: %v", err)
		}
	}()
	if port != ":443" {
		go servePort443(server, certFile, keyFile)
	}
}

// MARGO-DEV-MGMT-003: the WFM Client uses port 443 for Management Interface
// traffic. The mock serves the Management Interface on port 443 as well when
// it may bind that port (root, CAP_NET_BIND_SERVICE, or
// net.ipv4.ip_unprivileged_port_start at most 443); the journal records the
// port of every request.
var (
	port443Mu  sync.Mutex
	port443Err = "not started"
)

func servePort443(server *http.Server, certFile, keyFile string) {
	ln, err := net.Listen("tcp", ":443")
	port443Mu.Lock()
	if err != nil {
		port443Err = err.Error()
	} else {
		port443Err = ""
	}
	port443Mu.Unlock()
	if err != nil {
		log.Printf("[MIAF] no listener on port 443 (the port-443 scenario will be NOT RUN): %v", err)
		return
	}
	log.Printf("🔐 MIAF (mTLS) listener also on https://localhost:443")
	if err := server.ServeTLS(capturingListener{ln}, certFile, keyFile); err != nil && err != http.ErrServerClosed {
		log.Printf("[MIAF] port 443 listener stopped: %v", err)
	}
}

// GET /v1alpha2/margo/api/v1/test/port-443 — NOT part of the Margo spec:
// 200 when the mock serves the Management Interface on port 443, else 409.
func handleTestPort443(w http.ResponseWriter, r *http.Request) {
	port443Mu.Lock()
	reason := port443Err
	port443Mu.Unlock()
	if reason != "" {
		respondProblem(w, r, 409, "", "Conflict", "The mock WFM does not listen on port 443: "+reason)
		return
	}
	respondJSON(w, 200, map[string]interface{}{"port": 443, "listening": true})
}

// isLoopback: the connection comes from this host over loopback (the runner).
func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	ip := net.ParseIP(host)
	return err == nil && ip != nil && ip.IsLoopback()
}

// ── Stale connections ──
// A device keeps its connection open between requests. A connection made under
// another server certificate than the mock WFM presents now (a test window
// opened or closed since), or before the device was handed another Trust
// Bundle (mis.go), is closed after its request ("Connection: close" for
// HTTP/1.1; an HTTP/2 connection is closed shortly after the response), so the
// device's next request comes over a new full handshake it must validate.

var connStart sync.Map // remote addr -> time of its handshake

func reconnectStale(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stale := r.TLS != nil && len(r.TLS.PeerCertificates) > 0 && !isLoopback(r.RemoteAddr) && staleConnection(r.RemoteAddr)
		if stale {
			w.Header().Set("Connection", "close")
		}
		next.ServeHTTP(w, r)
		if c, ok := capturedConns.Load(r.RemoteAddr); stale && ok {
			time.AfterFunc(300*time.Millisecond, func() { c.(*capturingConn).Close() })
		}
	})
}

func staleConnection(addr string) bool {
	identity := "svid"
	if v, ok := connIdentity.Load(addr); ok {
		identity = v.(string)
	}
	if identity != currentServerIdentity() {
		return true
	}
	started, ok := connStart.Load(addr)
	return ok && started.(time.Time).Before(misBundleChangedAt())
}

// currentServerIdentity: what a new connection gets now (as in GetConfigForClient).
func currentServerIdentity() string {
	if untrustedIdentityActive() {
		return "untrusted"
	}
	if sw := activeSVIDWindow(); sw != nil {
		return sw.name
	}
	if legacyTLSActive() {
		return "legacy-tls"
	}
	if rc4Active() {
		return "rc4"
	}
	return "svid"
}
