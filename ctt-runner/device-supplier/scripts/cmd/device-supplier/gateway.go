package main

// See-thru gateways (rc.3 device-capabilities, "Gateways considerations";
// MARGO-DEV-MGMT-026, MGMT-033, MGMT-034). As the specification says, the WFM
// infers a gateway from the parent/child deviceId hierarchy and a non-hosting
// gateway from the absence of the workload-hosting fields. Every capabilities
// report is journaled with gateway.role "device"; once a child of that device
// is reported, the device's own reports are re-labelled "non-hosting" or
// "hosting" and carry the verdicts of the rules for that kind of gateway.

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

// JournalGateway is the gateway field of a capabilities journal entry.
type JournalGateway struct {
	Role string `json:"role"` // "device", "non-hosting" or "hosting"
	// non-hosting: the workload-hosting fields and otelCollector are omitted (MGMT-026)
	OmitsWorkloadFields string `json:"omits_workload_fields,omitempty"`
	// non-hosting: only the required identity fields are reported (MGMT-033)
	OnlyIdentityFields string `json:"only_identity_fields,omitempty"`
	// hosting: the workload-hosting fields are reported, with at least one
	// supported runtime and deployment type (MGMT-034)
	HostingComplete string `json:"hosting_complete,omitempty"`
}

// The presence of any of these marks a hosting device (rc.3 Properties, "Y*").
var workloadHostingFields = []string{"cpus", "memory", "storage", "peripherals", "interfaces", "supportedRuntimes", "supportedDeploymentTypes"}

var identityFields = map[string]bool{"id": true, "vendor": true, "modelNumber": true, "serialNumber": true}

// knownGateways: "<client> <deviceId>" of devices that reported a child.
var knownGateways sync.Map

// gatewayVerdicts judges a gateway's own capabilities document.
func gatewayVerdicts(body interface{}) *JournalGateway {
	doc, _ := body.(map[string]interface{})
	props, _ := doc["properties"].(map[string]interface{})
	var present, missing []string
	for _, f := range workloadHostingFields {
		if _, ok := props[f]; ok {
			present = append(present, f)
		} else {
			missing = append(missing, f)
		}
	}
	if len(present) == 0 {
		g := &JournalGateway{Role: "non-hosting", OmitsWorkloadFields: "pass", OnlyIdentityFields: "pass"}
		if _, ok := props["otelCollector"]; ok {
			g.OmitsWorkloadFields = "a see-thru gateway that hosts no workloads reports otelCollector; it must omit it with the workload-hosting fields"
		}
		var extra []string
		for k := range props {
			if !identityFields[k] {
				extra = append(extra, k)
			}
		}
		if len(extra) > 0 {
			sort.Strings(extra)
			g.OnlyIdentityFields = "a see-thru gateway that hosts no workloads reports properties other than the required identity fields (id, vendor, modelNumber, serialNumber): " + strings.Join(extra, ", ")
		}
		return g
	}
	g := &JournalGateway{Role: "hosting", HostingComplete: "pass"}
	var problems []string
	if len(missing) > 0 {
		problems = append(problems, "missing "+strings.Join(missing, ", "))
	}
	for _, f := range []string{"supportedRuntimes", "supportedDeploymentTypes"} {
		if list, ok := props[f].([]interface{}); ok && len(list) == 0 {
			problems = append(problems, f+" has no entry")
		}
	}
	if len(problems) > 0 {
		g.HostingComplete = fmt.Sprintf("a see-thru gateway that hosts workloads (it reports %s) must report all workload-hosting fields with at least one supported runtime and deployment type: %s",
			strings.Join(present, ", "), strings.Join(problems, "; "))
	}
	return g
}

// gatewayOfReport returns the gateway field for a capabilities report of
// deviceId by client: the verdicts when the device is known as a gateway.
func gatewayOfReport(client, deviceID string, body interface{}) *JournalGateway {
	if _, ok := knownGateways.Load(client + " " + deviceID); ok {
		return gatewayVerdicts(body)
	}
	return &JournalGateway{Role: "device"}
}

// noteChildReport marks the parent of a child device as a gateway and
// re-labels the parent's journaled capabilities reports.
func noteChildReport(client, deviceID string) {
	i := strings.LastIndex(deviceID, "/")
	if i <= 0 {
		return
	}
	parent := deviceID[:i]
	knownGateways.Store(client+" "+parent, true)
	journalMu.Lock()
	defer journalMu.Unlock()
	for j := range journalEntries {
		e := &journalEntries[j]
		if e.Client == client && e.Method == "PUT" && e.Path == "/api/v1/capabilities/"+parent {
			e.Gateway = gatewayVerdicts(e.Body)
		}
	}
}

// Gateway errors (rc.3 deployment-status, Error Attributes; MARGO-DEV-MGMT-081,
// MGMT-084). In a status report from a see-thru gateway, an error the gateway
// generated names the gateway's device id, with its full hierarchy, as its
// source; so does every error with a reserved gateway code (101, 102, 103).
// The expected gateway id is the parent of the report's deviceId
// ("gw/child" -> "gw"), or else one of the client's known gateways.
type JournalGatewayStatus struct {
	// an error that names a gateway as its source names it with its full
	// hierarchy (MGMT-081)
	ErrorSource string `json:"error_source,omitempty"`
	// an error with a reserved gateway code names the gateway (MGMT-084)
	ReservedSource string `json:"reserved_source,omitempty"`
	// the status for the deployment assigned to a child device has deviceId
	// with the child's full hierarchy (MGMT-069)
	ChildDeviceID string `json:"child_device_id,omitempty"`
	// the deployment assigned to any child device ("<gateway>/*") is placed on
	// a child device or answered with error 103 (MGMT-050)
	AutonomousPlacement string `json:"autonomous_placement,omitempty"`
}

var reservedGatewayCodes = map[string]bool{"101": true, "102": true, "103": true}

// gatewayIDsOf returns the client's known gateway device ids.
func gatewayIDsOf(client string) []string {
	var ids []string
	knownGateways.Range(func(k, _ interface{}) bool {
		if s := k.(string); strings.HasPrefix(s, client+" ") {
			ids = append(ids, strings.TrimPrefix(s, client+" "))
		}
		return true
	})
	sort.Strings(ids)
	return ids
}

// gatewayStatusVerdicts judges a status report from a see-thru gateway: its
// errors, and for the deployments aimed at a child device its deviceId; nil
// when no rule applies.
func gatewayStatusVerdicts(client, deploymentID string, body map[string]interface{}) *JournalGatewayStatus {
	res := &JournalGatewayStatus{}
	var codes []string
	for _, e := range statusErrors(body) {
		if e.code != "" {
			codes = append(codes, e.code)
		}
	}
	if field, verdict, ok := childPlacementVerdicts(client, deploymentID, body, codes); ok {
		if field == "child" {
			res.ChildDeviceID = verdict
		} else {
			res.AutonomousPlacement = verdict
		}
	}
	var expected []string
	if dev, _ := body["deviceId"].(string); strings.Contains(dev, "/") {
		expected = []string{dev[:strings.LastIndex(dev, "/")]}
	} else {
		expected = gatewayIDsOf(client)
	}
	if len(expected) == 0 {
		if res.ChildDeviceID == "" && res.AutonomousPlacement == "" {
			return nil
		}
		return res
	}
	isGateway := func(s string) bool {
		for _, g := range expected {
			if s == g {
				return true
			}
		}
		return false
	}
	// Every name of a gateway of this client: its full id, and for a
	// gateway below another one also its last segment (the short form).
	gatewayNames := map[string]string{}
	for _, g := range append(append([]string{}, expected...), gatewayIDsOf(client)...) {
		gatewayNames[g] = g
		if i := strings.LastIndex(g, "/"); i >= 0 {
			if _, taken := gatewayNames[g[i+1:]]; !taken {
				gatewayNames[g[i+1:]] = g
			}
		}
	}
	var reservedBad, deviceBad []string
	for _, e := range statusErrors(body) {
		if reservedGatewayCodes[e.code] {
			if res.ReservedSource == "" {
				res.ReservedSource = "pass"
			}
			if !isGateway(e.source) {
				reservedBad = append(reservedBad, fmt.Sprintf("%s code %s has source %q", e.where, e.code, e.source))
			}
		}
		// An error that names a gateway as its source was generated by that
		// gateway: the name must carry the full hierarchy ("gw/sub", not
		// "sub"). Other sources (the deployment, a component, a child device)
		// are judged by the component and status error rules instead.
		if full, ok := gatewayNames[e.source]; ok {
			if res.ErrorSource == "" {
				res.ErrorSource = "pass"
			}
			if full != e.source {
				deviceBad = append(deviceBad, fmt.Sprintf("%s has source %q, the gateway %q without its full hierarchy", e.where, e.source, full))
			}
		}
	}
	want := strings.Join(expected, " or ")
	if len(reservedBad) > 0 {
		res.ReservedSource = fmt.Sprintf("a reserved gateway error must name the gateway id with its full hierarchy (%s): %s", want, strings.Join(reservedBad, "; "))
	}
	if len(deviceBad) > 0 {
		res.ErrorSource = "an error the see-thru gateway generated must name the gateway id with its full hierarchy: " + strings.Join(deviceBad, "; ")
	}
	if res.ReservedSource == "" && res.ErrorSource == "" && res.ChildDeviceID == "" && res.AutonomousPlacement == "" {
		return nil
	}
	return res
}

type gwError struct{ where, code, source string }

// statusErrors: the status.error and components[].error of a status report.
func statusErrors(body map[string]interface{}) []gwError {
	var errs []gwError
	add := func(where string, v interface{}) {
		e, _ := v.(map[string]interface{})
		if e == nil {
			return
		}
		code := strings.TrimSpace(fmt.Sprintf("%v", e["code"]))
		if code == "<nil>" {
			code = ""
		}
		source, _ := e["source"].(string)
		if code == "" && source == "" {
			return
		}
		errs = append(errs, gwError{where, code, source})
	}
	if st, ok := body["status"].(map[string]interface{}); ok {
		add("status.error", st["error"])
	}
	if comps, ok := body["components"].([]interface{}); ok {
		for i, c := range comps {
			if cm, ok := c.(map[string]interface{}); ok {
				add(fmt.Sprintf("components[%d].error", i), cm["error"])
			}
		}
	}
	return errs
}

// Deployments aimed at a see-thru gateway's child devices (rc.3 desired-state
// metadata.deviceId; MARGO-DEV-MGMT-069, MGMT-050). Both are the default
// deployment, assigned to "<gateway>/<child>" (the first child device the
// gateway reported and the WFM accepted) or to "<gateway>/*" (the gateway
// chooses the child device). The gateway is one the client reported a child
// of: its own device when that is a gateway, else its top-level gateway.
const (
	gatewayChildDeploymentID    = "5f0c1c1e-2b7a-4c58-9d3e-1a2b3c4d5e18"
	gatewayAnyChildDeploymentID = "5f0c1c1e-2b7a-4c58-9d3e-1a2b3c4d5e19"
)

// firstChildOf: gateway deviceId -> the first accepted child deviceId.
var firstChildOf sync.Map

// gatewayTargets: "<client deviceId> <deploymentId>" -> the deviceId the
// deployment is assigned to. Fixed when first assigned, so the deployment
// keeps its digest.
var gatewayTargets sync.Map

// noteAcceptedChild records a child device whose capabilities report the WFM
// accepted.
func noteAcceptedChild(deviceID string) {
	if i := strings.LastIndex(deviceID, "/"); i > 0 {
		firstChildOf.LoadOrStore(deviceID[:i], deviceID)
	}
}

// assignGatewayTargets fixes the deviceId of the deployments aimed at child
// devices when they are assigned to the client whose device is deviceID.
func assignGatewayTargets(client, deviceID string, deploymentIDs []string) {
	gw := ""
	for _, g := range gatewayIDsOf(client) {
		if g == deviceID {
			gw = g
			break
		}
		if gw == "" || strings.Count(g, "/") < strings.Count(gw, "/") {
			gw = g
		}
	}
	if gw == "" {
		return
	}
	for _, id := range deploymentIDs {
		switch id {
		case gatewayChildDeploymentID:
			if c, ok := firstChildOf.Load(gw); ok {
				gatewayTargets.LoadOrStore(deviceID+" "+id, c.(string))
			}
		case gatewayAnyChildDeploymentID:
			gatewayTargets.LoadOrStore(deviceID+" "+id, gw+"/*")
		}
	}
}

// deploymentDeviceID is the deviceId a deployment of the client whose device
// is deviceID is assigned to.
func deploymentDeviceID(deviceID, deploymentID string) string {
	if t, ok := gatewayTargets.Load(deviceID + " " + deploymentID); ok {
		return t.(string)
	}
	if deploymentID == gatewayAnyChildDeploymentID {
		return deviceID + "/*"
	}
	return deviceID
}

// clientDeviceID is the device the client's deployments are assigned to.
func clientDeviceID(client string) string {
	miafClientsMu.RLock()
	defer miafClientsMu.RUnlock()
	return miafClients[client].DeviceID
}

// childPlacementVerdicts judges a status for one of the deployments aimed at
// a child device; ok is false when the status is not for one of them or does
// not decide yet (pending, no error, no child named).
func childPlacementVerdicts(client, deploymentID string, body map[string]interface{}, codes []string) (field, verdict string, ok bool) {
	if deploymentID != gatewayChildDeploymentID && deploymentID != gatewayAnyChildDeploymentID {
		return "", "", false
	}
	target := deploymentDeviceID(clientDeviceID(client), deploymentID)
	dev, _ := body["deviceId"].(string)
	state := ""
	if st, ok := body["status"].(map[string]interface{}); ok {
		state, _ = st["state"].(string)
	}
	if deploymentID == gatewayChildDeploymentID {
		if !strings.Contains(target, "/") {
			return "", "", false // no child device known: the deployment went to the gateway itself
		}
		switch {
		case dev == target:
			return "child", "pass", true
		case dev == "":
			return "child", fmt.Sprintf("the status for deployment %s, assigned to the child device %s, has no deviceId; it must include deviceId with the full device hierarchy (%s)", deploymentID, target, target), true
		case dev == target[strings.LastIndex(target, "/")+1:]:
			return "child", fmt.Sprintf("the status for deployment %s has deviceId %q, the child device without its full hierarchy (%s)", deploymentID, dev, target), true
		default:
			return "child", fmt.Sprintf("the status for deployment %s, assigned to the child device %s, has deviceId %q; it must be %s", deploymentID, target, dev, target), true
		}
	}
	gw := strings.TrimSuffix(target, "/*")
	placed := strings.HasPrefix(dev, gw+"/") && !strings.Contains(dev, "*")
	for _, c := range codes {
		if c == "103" {
			return "any", "pass", true
		}
	}
	if placed {
		return "any", "pass", true
	}
	if state == "pending" && len(codes) == 0 {
		return "", "", false // the gateway may still be choosing the child device
	}
	errs := "no error"
	if len(codes) > 0 {
		errs = "error code " + strings.Join(codes, ", ")
	}
	return "any", fmt.Sprintf("deployment %s is assigned to %s (any child device): the gateway must place it on a child device (status deviceId %s/<child>) or send error 103 Autonomous placement not supported; the status has state %q, deviceId %q and %s", deploymentID, target, gw, state, dev, errs), true
}
