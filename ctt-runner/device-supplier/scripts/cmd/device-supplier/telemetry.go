package main

import (
	"compress/gzip"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Observability content (rc.3 collecting-workload-observability-data,
// Container Platform Observability Requirements and Workload Observability
// Default Telemetry): the OTLP receiver keeps an inventory of what the
// device's collector pushes — metric names, resource attribute keys, log
// attribute keys — and judges it against the default output of the receivers
// the specification names. Each push is journaled for the device client
// (path /ctt/otlp/v1/<signal>, field telemetry) so observe steps can read it.
//
// The specification lists metric groups ("CPU Time"), not names; each item
// below is a group, met when any of its names arrived.

// telemetryWindow: verdicts are given only after telemetry has arrived for
// this long, so every receiver had at least a few collection intervals.
const telemetryWindow = 90 * time.Second

type telemetryItem struct {
	label string
	names []string // any of these metric names (or attribute keys)
}

func items(spec ...string) []telemetryItem {
	out := make([]telemetryItem, 0, len(spec))
	for _, s := range spec {
		names := strings.Split(s, "|")
		out = append(out, telemetryItem{label: names[0], names: names})
	}
	return out
}

var (
	// Host Metrics Receiver (System targets in the table). Paging usage is not
	// required: a host without swap has none, and the paging scraper is already
	// shown by paging faults and operations.
	hostItems = items("system.cpu.time", "system.cpu.load_average.1m", "system.cpu.load_average.5m", "system.cpu.load_average.15m",
		"system.memory.usage", "system.disk.io", "system.disk.io_time", "system.disk.weighted_io_time", "system.disk.operations",
		"system.disk.pending_operations", "system.disk.operation_time", "system.filesystem.usage", "system.filesystem.inodes.usage",
		"system.network.connections", "system.network.errors", "system.network.io", "system.network.packets", "system.network.dropped",
		"system.paging.faults", "system.paging.operations", "system.processes.count", "system.processes.created",
		"process.cpu.time", "process.disk.io", "process.memory.usage", "process.memory.virtual")
	// Docker Stats Receiver. Total cache exists on cgroup v1 hosts only; cgroup v2 reports file memory instead.
	dockerItems = items("container.cpu.usage.kernelmode", "container.cpu.usage.total", "container.cpu.usage.usermode", "container.cpu.utilization",
		"container.memory.file", "container.memory.usage.limit", "container.memory.percent", "container.memory.total_cache|container.memory.file",
		"container.memory.usage.total", "container.network.io.usage.rx_bytes", "container.network.io.usage.tx_bytes",
		"container.network.io.usage.rx_dropped", "container.network.io.usage.tx_dropped")
	// Podman Stats Receiver.
	podmanItems = items("container.cpu.usage.total", "container.cpu.usage.percpu", "container.cpu.usage.system", "container.cpu.percent",
		"container.memory.usage.total", "container.memory.usage.limit", "container.memory.percent", "container.network.io.usage.rx_bytes",
		"container.network.io.usage.tx_bytes", "container.blockio.io_service_bytes_recursive.read", "container.blockio.io_service_bytes_recursive.write")
	// Kubernetes Cluster Receiver: the metrics of objects every cluster has
	// (pods, namespaces, containers, deployments, replica sets). Metrics of
	// optional objects (HPA, jobs, cron jobs, quotas, limits) appear only when
	// such objects exist and are not required here.
	clusterItems = items("k8s.pod.phase", "k8s.namespace.phase", "k8s.container.ready", "k8s.container.restarts",
		"k8s.deployment.available", "k8s.deployment.desired", "k8s.replicaset.available", "k8s.replicaset.desired")
	// Kubelet Stats Receiver (utilization was renamed usage in newer receivers).
	kubeletItems = items("k8s.node.cpu.time", "k8s.node.cpu.utilization|k8s.node.cpu.usage", "k8s.node.memory.available", "k8s.node.memory.usage",
		"k8s.node.memory.rss", "k8s.node.memory.working_set", "k8s.node.memory.page_faults", "k8s.node.memory.major_page_faults",
		"k8s.node.filesystem.available", "k8s.node.filesystem.capacity", "k8s.node.filesystem.usage", "k8s.node.network.io", "k8s.node.network.errors",
		"k8s.pod.cpu.time", "k8s.pod.cpu.utilization|k8s.pod.cpu.usage", "k8s.pod.memory.available", "k8s.pod.memory.usage", "k8s.pod.memory.rss",
		"k8s.pod.memory.working_set", "k8s.pod.memory.page_faults", "k8s.pod.memory.major_page_faults", "k8s.pod.filesystem.available",
		"k8s.pod.filesystem.capacity", "k8s.pod.filesystem.usage", "k8s.pod.network.io", "k8s.pod.network.errors",
		"container.cpu.time", "container.cpu.utilization|container.cpu.usage", "container.memory.available", "container.memory.usage",
		"container.memory.rss", "container.memory.working_set", "container.memory.page_faults", "container.memory.major_page_faults",
		"container.filesystem.available", "container.filesystem.capacity", "container.filesystem.usage",
		"k8s.volume.available", "k8s.volume.capacity", "k8s.volume.inodes", "k8s.volume.inodes.free", "k8s.volume.inodes.used")
	// Kubernetes Events Receiver: log record attributes.
	eventItems = items("k8s.event.reason", "k8s.event.name", "k8s.event.uid")
	// Kubernetes Attributes Processor: resource attributes.
	attributeItems = items("k8s.namespace.name", "k8s.pod.name", "k8s.pod.uid", "k8s.pod.start_time", "k8s.deployment.name", "k8s.node.name")
)

type telemetryInventory struct {
	first        time.Time
	metrics      map[string]bool
	resourceKeys map[string]bool
	logKeys      map[string]bool
}

var (
	inventoryMu sync.Mutex
	inventory   = telemetryInventory{metrics: map[string]bool{}, resourceKeys: map[string]bool{}, logKeys: map[string]bool{}}
)

// readOTLPBody reads a push body, decoding Content-Encoding: gzip.
func readOTLPBody(r *http.Request) ([]byte, error) {
	var reader io.Reader = io.LimitReader(r.Body, 32<<20)
	if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
		gz, err := gzip.NewReader(reader)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		reader = gz
	}
	return io.ReadAll(reader)
}

// recordOTLP adds a push to the inventory and journals it for the device.
func recordOTLP(r *http.Request, signal string, body []byte) {
	json := strings.Contains(r.Header.Get("Content-Type"), "json")
	inventoryMu.Lock()
	if inventory.first.IsZero() {
		inventory.first = time.Now()
	}
	if json {
		walkOTLPJSON(body, &inventory)
	} else {
		walkOTLPProto(signal, body, &inventory)
	}
	inventoryMu.Unlock()

	client := telemetryOwner()
	appendJournal(JournalEntry{
		Time:      time.Now().UTC().Format(time.RFC3339),
		Client:    client,
		Remote:    strings.Split(r.RemoteAddr, ":")[0],
		Method:    "POST",
		Path:      "/ctt/otlp/v1/" + signal,
		Status:    200,
		Headers:   map[string]string{"Content-Type": r.Header.Get("Content-Type"), "Content-Encoding": r.Header.Get("Content-Encoding")},
		Telemetry: telemetryVerdicts(client),
	})
}

// telemetryVerdicts judges the inventory: "pass" or what is missing, per
// group; a group that does not apply to the device (by its reported
// supportedDeploymentTypes) has no verdict. Nothing before telemetryWindow.
func telemetryVerdicts(client string) map[string]string {
	inventoryMu.Lock()
	defer inventoryMu.Unlock()
	if inventory.first.IsZero() || time.Since(inventory.first) < telemetryWindow {
		return map[string]string{"collecting": fmt.Sprintf("%.0f s of %.0f s", time.Since(inventory.first).Seconds(), telemetryWindow.Seconds())}
	}
	types := deploymentTypesOf(client)
	out := map[string]string{"host": missing(hostItems, inventory.metrics)}
	if types["compose"] {
		docker, podman := missing(dockerItems, inventory.metrics), missing(podmanItems, inventory.metrics)
		switch {
		case docker == "pass" || podman == "pass":
			out["container"] = "pass"
		case len(docker) <= len(podman):
			out["container"] = "Docker Stats Receiver default output: " + docker
		default:
			out["container"] = "Podman Stats Receiver default output: " + podman
		}
	}
	if types["helm"] {
		out["k8s-cluster"] = missing(clusterItems, inventory.metrics)
		out["k8s-kubelet"] = missing(kubeletItems, inventory.metrics)
		out["k8s-events"] = missing(eventItems, inventory.logKeys)
		out["k8s-attributes"] = missing(attributeItems, inventory.resourceKeys)
	}
	return out
}

// missing is "pass", or the items none of whose names arrived.
func missing(want []telemetryItem, have map[string]bool) string {
	var gone []string
	for _, it := range want {
		found := false
		for _, n := range it.names {
			found = found || have[n]
		}
		if !found {
			gone = append(gone, it.label)
		}
	}
	if len(gone) == 0 {
		return "pass"
	}
	return fmt.Sprintf("missing %d of %d: %s", len(gone), len(want), strings.Join(gone, ", "))
}

// knownDeploymentType maps a reported deployment type to helm, compose or
// custom: rc.3 says a WFM MUST default to custom for a type it does not know.
func knownDeploymentType(t string) string {
	switch t = strings.ToLower(t); t {
	case "helm", "compose":
		return t
	}
	return "custom"
}

func deploymentTypesOf(client string) map[string]bool {
	out := map[string]bool{}
	miafClientsMu.RLock()
	caps := miafClients[client].Capabilities
	miafClientsMu.RUnlock()
	if vals, ok := getFieldValues(caps, "properties.supportedDeploymentTypes"); ok {
		for _, v := range vals {
			if list, isList := v.([]interface{}); isList {
				for _, x := range list {
					out[knownDeploymentType(fmt.Sprint(x))] = true
				}
			} else {
				out[knownDeploymentType(fmt.Sprint(v))] = true
			}
		}
	}
	return out
}

// telemetryOwner: a collector push carries no SPIFFE ID; it belongs to the
// device under test, the client that most recently sent a Management
// Interface request other than the CTT's own client.
func telemetryOwner() string {
	own := cttClientSPIFFEID()
	journalMu.Lock()
	defer journalMu.Unlock()
	for i := len(journalEntries) - 1; i >= 0; i-- {
		e := journalEntries[i]
		if e.Client != "" && e.Client != own && strings.HasPrefix(e.Path, "/api/v1/") {
			return e.Client
		}
	}
	return ""
}

var (
	cttClientOnce sync.Once
	cttClientID   string
)

// cttClientSPIFFEID: the SPIFFE ID of the CTT's own WFM Client SVID (svid-cert.pem).
func cttClientSPIFFEID() string {
	cttClientOnce.Do(func() {
		pemBytes, err := os.ReadFile(filepath.Join(filepath.Dir(os.Getenv("MIAF_SERVER_CERT")), "svid-cert.pem"))
		if err != nil {
			return
		}
		if block, _ := pem.Decode(pemBytes); block != nil {
			if cert, err := x509.ParseCertificate(block.Bytes); err == nil && len(cert.URIs) == 1 {
				cttClientID = cert.URIs[0].String()
			}
		}
	})
	return cttClientID
}

// ---- OTLP JSON ----

func walkOTLPJSON(body []byte, inv *telemetryInventory) {
	var doc map[string]interface{}
	if json.Unmarshal(body, &doc) != nil {
		return
	}
	for _, top := range []string{"resourceMetrics", "resourceLogs", "resourceSpans"} {
		list, _ := doc[top].([]interface{})
		for _, rm := range list {
			m, _ := rm.(map[string]interface{})
			if res, ok := m["resource"].(map[string]interface{}); ok {
				addKeys(res["attributes"], inv.resourceKeys)
			}
			for _, scopeKey := range []string{"scopeMetrics", "scopeLogs"} {
				scopes, _ := m[scopeKey].([]interface{})
				for _, s := range scopes {
					sm, _ := s.(map[string]interface{})
					metrics, _ := sm["metrics"].([]interface{})
					for _, x := range metrics {
						if mm, ok := x.(map[string]interface{}); ok {
							if name, ok := mm["name"].(string); ok {
								inv.metrics[name] = true
							}
						}
					}
					records, _ := sm["logRecords"].([]interface{})
					for _, x := range records {
						if lr, ok := x.(map[string]interface{}); ok {
							addKeys(lr["attributes"], inv.logKeys)
						}
					}
				}
			}
		}
	}
}

func addKeys(attrs interface{}, into map[string]bool) {
	list, _ := attrs.([]interface{})
	for _, a := range list {
		if kv, ok := a.(map[string]interface{}); ok {
			if k, ok := kv["key"].(string); ok {
				into[k] = true
			}
		}
	}
}

// ---- OTLP protobuf (only the fields needed: names and attribute keys) ----
//
// Export{Metrics,Logs,Trace}ServiceRequest: 1 = Resource{Metrics,Logs,Spans}
//   Resource{Metrics,Logs}: 1 = Resource (1 = KeyValue attributes), 2 = Scope{Metrics,Logs}
//   ScopeMetrics: 2 = Metric (1 = name);  ScopeLogs: 2 = LogRecord (6 = KeyValue attributes)
//   KeyValue: 1 = key

func walkOTLPProto(signal string, body []byte, inv *telemetryInventory) {
	for _, rm := range protoFields(body, 1) {
		for _, res := range protoFields(rm, 1) {
			for _, kv := range protoFields(res, 1) {
				for _, k := range protoFields(kv, 1) {
					inv.resourceKeys[string(k)] = true
				}
			}
		}
		for _, scope := range protoFields(rm, 2) {
			for _, item := range protoFields(scope, 2) {
				switch signal {
				case "metrics":
					for _, name := range protoFields(item, 1) {
						inv.metrics[string(name)] = true
					}
				case "logs":
					for _, kv := range protoFields(item, 6) {
						for _, k := range protoFields(kv, 1) {
							inv.logKeys[string(k)] = true
						}
					}
				}
			}
		}
	}
}

// protoFields returns the length-delimited values of field number num in a
// protobuf message, skipping every other field.
func protoFields(msg []byte, num uint64) [][]byte {
	var out [][]byte
	for i := 0; i < len(msg); {
		key, n := uvarint(msg[i:])
		if n <= 0 {
			return out
		}
		i += n
		switch key & 7 {
		case 0: // varint
			_, m := uvarint(msg[i:])
			if m <= 0 {
				return out
			}
			i += m
		case 1: // 64-bit
			i += 8
		case 2: // length-delimited
			l, m := uvarint(msg[i:])
			if m <= 0 || i+m+int(l) > len(msg) {
				return out
			}
			i += m
			if key>>3 == num {
				out = append(out, msg[i:i+int(l)])
			}
			i += int(l)
		case 5: // 32-bit
			i += 4
		default:
			return out
		}
	}
	return out
}

func uvarint(b []byte) (uint64, int) {
	var x uint64
	for i, c := range b {
		if i == 10 {
			return 0, -1
		}
		x |= uint64(c&0x7f) << (7 * uint(i))
		if c < 0x80 {
			return x, i + 1
		}
	}
	return 0, 0
}

// telemetryInventoryNames: what has arrived, for /health/telemetry.
func telemetryInventoryNames() map[string][]string {
	inventoryMu.Lock()
	defer inventoryMu.Unlock()
	return map[string][]string{"metrics": sortedKeys(inventory.metrics), "resource_attributes": sortedKeys(inventory.resourceKeys), "log_attributes": sortedKeys(inventory.logKeys)}
}

// sortedKeys: the keys of m in order.
func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
