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

// gatewayStatusVerdicts judges the errors of a status report from a see-thru
// gateway; nil when the client is not known as one or no error applies.
func gatewayStatusVerdicts(client string, body map[string]interface{}) *JournalGatewayStatus {
	var expected []string
	if dev, _ := body["deviceId"].(string); strings.Contains(dev, "/") {
		expected = []string{dev[:strings.LastIndex(dev, "/")]}
	} else {
		expected = gatewayIDsOf(client)
	}
	if len(expected) == 0 {
		return nil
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
	type gwError struct{ where, code, source string }
	var errs []gwError
	add := func(where string, v interface{}) {
		e, _ := v.(map[string]interface{})
		code := strings.TrimSpace(fmt.Sprintf("%v", e["code"]))
		source, _ := e["source"].(string)
		if e == nil || (code == "" || code == "<nil>") && source == "" {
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
	res := &JournalGatewayStatus{}
	var reservedBad, deviceBad []string
	for _, e := range errs {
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
	if res.ReservedSource == "" && res.ErrorSource == "" {
		return nil
	}
	return res
}
