package main

// A minimal OCI registry (Distribution API, pull only) on the CTT port (3001)
// for MARGO-DEV-REG-002: "Device implementations MUST verify the OCI digest of
// a pulled Compose Archive blob before extracting it."
//
// It serves Margo Compose components, each in its own deployment (the probes of
// the MGMT-037 deployments too, see cpu_entries.go). For REG-002:
//   - ctt-probe-reg-digest-guard (deployment 5e1a): an honest probe archive.
//     When its probe reports, the device can pull from this registry.
//   - ctt-probe-reg-digest (deployment 5e1b): the manifest names the digest of
//     the archive as published, but the blob served under that digest is a
//     different archive of a probe service "tampered" (the size in the
//     manifest is the size of what is served, so only the digest is wrong).
//     A device that verifies the digest refuses it; one that extracts it runs
//     the tampered probe, which reports.
//
// The archives are built at first use from sample-apps/probe/probe.py, with the
// CTT's own address in CTT_REPORT_URL, so they need no push to a registry.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
)

const (
	regDigestGuardDeploymentID = "5f0c1c1e-2b7a-4c58-9d3e-1a2b3c4d5e1a"
	regDigestDeploymentID      = "5f0c1c1e-2b7a-4c58-9d3e-1a2b3c4d5e1b"
	// cttRegistryPathPrefix: the repositories of this registry, /v2/ctt/<name>.
	cttRegistryPathPrefix = "/v2/ctt/"
	cttRegistryRevision   = "1.0.0"

	ociManifestType    = "application/vnd.oci.image.manifest.v1+json"
	ociEmptyType       = "application/vnd.oci.empty.v1+json"
	margoArtifactType  = "application/vnd.org.margo.component.compose+json"
	margoComposeLayer  = "application/vnd.org.margo.component.compose.tar+gzip"
	probeImage         = "python:3.12-alpine"
	probeScriptPath    = "sample-apps/probe/probe.py"
	cttRegistryAPIHdr  = "Docker-Distribution-API-Version"
	cttRegistryDigHdr  = "Docker-Content-Digest"
	ociEmptyJSONDigest = "sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a"
)

// registryArtifact is one repository: its manifest and the blobs served under
// each digest (for the tampered one, not the content of that digest).
type registryArtifact struct {
	deploymentID   string
	manifest       []byte
	manifestDigest string
	blobs          map[string][]byte
}

var (
	cttRegistryOnce      sync.Once
	cttRegistryArtifacts map[string]*registryArtifact
	cttRegistryErr       error

	cttHostOnce sync.Once
	cttHost     string
)

// cttHostAddress is the address a device uses to reach this host, as the CLI
// shows it: CTT_HOST_ADDRESS when set, otherwise the source address of the
// default route, otherwise localhost.
func cttHostAddress() string {
	cttHostOnce.Do(func() {
		cttHost = "localhost"
		if v := strings.TrimSpace(os.Getenv("CTT_HOST_ADDRESS")); v != "" {
			cttHost = v
			return
		}
		// A UDP "connection" sends nothing: it only picks the route's source address.
		if c, err := net.Dial("udp", "192.0.2.1:9"); err == nil {
			cttHost = c.LocalAddr().(*net.UDPAddr).IP.String()
			c.Close()
		}
	})
	return cttHost
}

// cttHostPort is host:port of this host on the CTT port, IPv6 in brackets.
func cttHostPort() string {
	return net.JoinHostPort(cttHostAddress(), strings.TrimPrefix(WFMPort, ":"))
}

// cttRegistryURL is the {{cttRegistry}} of the deployment templates.
func cttRegistryURL() string {
	return "oci://" + cttHostPort() + "/ctt"
}

// registryDeploymentID is the deployment whose component is in repository name.
func registryDeploymentID(name string) string {
	if err := loadCTTRegistry(); err != nil {
		return ""
	}
	if a, ok := cttRegistryArtifacts[name]; ok {
		return a.deploymentID
	}
	return ""
}

func digestOf(b []byte) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256(b))
}

// probeCompose is the compose.yaml of a probe service, as build_archives.py
// writes it: the probe script inline (configs.content).
func probeCompose(deploymentID, service, script string) []byte {
	var b strings.Builder
	q := func(s string) string { v, _ := json.Marshal(s); return string(v) }
	b.WriteString("# CTT probe workload (sample-apps/probe), served by the mock WFM registry.\n")
	b.WriteString("services:\n")
	fmt.Fprintf(&b, "  %s:\n    image: %s\n", service, probeImage)
	b.WriteString("    command: [\"python3\", \"/probe.py\"]\n    environment:\n")
	fmt.Fprintf(&b, "      CTT_REPORT_URL: %s\n", q("https://"+cttHostPort()+miPathPrefix+"/ctt/probe"))
	fmt.Fprintf(&b, "      CTT_DEPLOYMENT_ID: %s\n", q(deploymentID))
	fmt.Fprintf(&b, "      CTT_SERVICE: %s\n", q(service))
	b.WriteString("    configs:\n      - source: probe\n        target: /probe.py\n")
	b.WriteString("configs:\n  probe:\n    content: |\n")
	for _, line := range strings.Split(strings.TrimRight(script, "\n"), "\n") {
		if line != "" {
			b.WriteString("      " + line)
		}
		b.WriteString("\n")
	}
	return []byte(b.String())
}

// composeArchive is a Compose Archive: one top-level directory holding
// compose.yaml. Built byte for byte the same every time (no timestamps).
func composeArchive(top string, compose []byte) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	epoch := time.Unix(0, 0)
	if err := tw.WriteHeader(&tar.Header{Name: top + "/", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: epoch}); err != nil {
		return nil, err
	}
	if err := tw.WriteHeader(&tar.Header{Name: top + "/compose.yaml", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(compose)), ModTime: epoch}); err != nil {
		return nil, err
	}
	if _, err := tw.Write(compose); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// componentManifest is the OCI manifest of a Margo Compose component, as
// push-probes.sh (oras push) publishes it: an empty config and one layer.
func componentManifest(name string, layerDigest string, layerSize int) ([]byte, error) {
	type descriptor struct {
		MediaType   string            `json:"mediaType"`
		Digest      string            `json:"digest"`
		Size        int               `json:"size"`
		Data        string            `json:"data,omitempty"`
		Annotations map[string]string `json:"annotations,omitempty"`
	}
	file := fmt.Sprintf("%s-%s-compose.tar.gz", name, cttRegistryRevision)
	return json.Marshal(struct {
		SchemaVersion int               `json:"schemaVersion"`
		MediaType     string            `json:"mediaType"`
		ArtifactType  string            `json:"artifactType"`
		Config        descriptor        `json:"config"`
		Layers        []descriptor      `json:"layers"`
		Annotations   map[string]string `json:"annotations"`
	}{
		SchemaVersion: 2,
		MediaType:     ociManifestType,
		ArtifactType:  margoArtifactType,
		Config:        descriptor{MediaType: ociEmptyType, Digest: ociEmptyJSONDigest, Size: 2, Data: "e30="},
		Layers: []descriptor{{MediaType: margoComposeLayer, Digest: layerDigest, Size: layerSize, Annotations: map[string]string{
			"org.opencontainers.image.title": file,
			"org.margo.component.type":       "compose",
			"org.margo.component.version":    cttRegistryRevision,
		}}},
		Annotations: map[string]string{
			"org.opencontainers.image.title":       name,
			"org.opencontainers.image.version":     cttRegistryRevision,
			"org.opencontainers.image.authors":     "Margo CTT",
			"org.opencontainers.image.description": "CTT probe workload",
		},
	})
}

func loadCTTRegistry() error {
	cttRegistryOnce.Do(func() {
		script, err := os.ReadFile(probeScriptPath)
		if err != nil {
			cttRegistryErr = fmt.Errorf("the probe script is needed for the CTT registry: %w", err)
			return
		}
		build := func(name, deploymentID, service string) ([]byte, error) {
			return composeArchive(name, probeCompose(deploymentID, service, string(script)))
		}
		add := func(name, deploymentID string, declared string, served []byte) error {
			manifest, err := componentManifest(name, declared, len(served))
			if err != nil {
				return err
			}
			cttRegistryArtifacts[name] = &registryArtifact{
				deploymentID:   deploymentID,
				manifest:       manifest,
				manifestDigest: digestOf(manifest),
				blobs:          map[string][]byte{declared: served, ociEmptyJSONDigest: []byte("{}")},
			}
			return nil
		}
		cttRegistryArtifacts = map[string]*registryArtifact{}
		guard, err := build("ctt-probe-reg-digest-guard", regDigestGuardDeploymentID, "guard")
		if err == nil {
			err = add("ctt-probe-reg-digest-guard", regDigestGuardDeploymentID, digestOf(guard), guard)
		}
		var published, tampered []byte
		if err == nil {
			published, err = build("ctt-probe-reg-digest", regDigestDeploymentID, "original")
		}
		if err == nil {
			tampered, err = build("ctt-probe-reg-digest", regDigestDeploymentID, "tampered")
		}
		if err == nil {
			err = add("ctt-probe-reg-digest", regDigestDeploymentID, digestOf(published), tampered)
		}
		// Honest probes of the MGMT-037 deployments (cpu_entries.go): a device
		// that finds their CPU requirement satisfied can pull and run them.
		for name, id := range map[string]string{"ctt-probe-cpu-beyond-total": cpuBeyondTotalDeploymentID, "ctt-probe-cpu-summed": cpuSummedDeploymentID} {
			if err != nil {
				break
			}
			var archive []byte
			if archive, err = build(name, id, "probe"); err == nil {
				err = add(name, id, digestOf(archive), archive)
			}
		}
		cttRegistryErr = err
		if err == nil {
			log.Printf("[Registry] CTT registry at %s (REG-002 components; probes report to https://%s)", cttRegistryURL(), cttHostPort())
		}
	})
	return cttRegistryErr
}

// registryError answers in the error format of the OCI Distribution Spec.
func registryError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"errors": []map[string]string{{"code": code, "message": message}}})
}

func registryContent(w http.ResponseWriter, r *http.Request, mediaType, digest string, body []byte) {
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set(cttRegistryDigHdr, digest)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

// GET /v2/ — the registry answers anonymous pulls.
func handleRegistryBase(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(cttRegistryAPIHdr, "registry/2.0")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte("{}"))
	}
}

// GET|HEAD /v2/ctt/{name}/manifests/{reference} — by tag 1.0.0 or by digest.
func handleRegistryManifest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(cttRegistryAPIHdr, "registry/2.0")
	if err := loadCTTRegistry(); err != nil {
		registryError(w, http.StatusServiceUnavailable, "UNAVAILABLE", err.Error())
		return
	}
	vars := mux.Vars(r)
	a, ok := cttRegistryArtifacts[vars["name"]]
	if !ok {
		registryError(w, http.StatusNotFound, "NAME_UNKNOWN", "repository name not known to registry")
		return
	}
	if ref := vars["reference"]; ref != cttRegistryRevision && ref != a.manifestDigest {
		registryError(w, http.StatusNotFound, "MANIFEST_UNKNOWN", "manifest unknown")
		return
	}
	registryContent(w, r, ociManifestType, a.manifestDigest, a.manifest)
}

// GET|HEAD /v2/ctt/{name}/blobs/{digest}
func handleRegistryBlob(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(cttRegistryAPIHdr, "registry/2.0")
	if err := loadCTTRegistry(); err != nil {
		registryError(w, http.StatusServiceUnavailable, "UNAVAILABLE", err.Error())
		return
	}
	vars := mux.Vars(r)
	a, ok := cttRegistryArtifacts[vars["name"]]
	if !ok {
		registryError(w, http.StatusNotFound, "NAME_UNKNOWN", "repository name not known to registry")
		return
	}
	blob, ok := a.blobs[vars["digest"]]
	if !ok {
		registryError(w, http.StatusNotFound, "BLOB_UNKNOWN", "blob unknown to registry")
		return
	}
	mediaType := "application/octet-stream"
	if vars["digest"] == ociEmptyJSONDigest {
		mediaType = ociEmptyType
	}
	registryContent(w, r, mediaType, vars["digest"], blob)
}

// registryBlobVerdict is the journal's registry_blob of a request: whether the
// blob served does not match the digest it was requested by.
func registryBlobVerdict(r *http.Request, path string, status int) string {
	if r.Method != http.MethodGet || status != http.StatusOK || !strings.HasPrefix(path, cttRegistryPathPrefix) {
		return ""
	}
	vars := mux.Vars(r)
	a, ok := cttRegistryArtifacts[vars["name"]]
	if !ok || vars["digest"] == "" {
		return ""
	}
	if blob, ok := a.blobs[vars["digest"]]; ok && digestOf(blob) != vars["digest"] {
		return "digest-mismatch"
	}
	return ""
}

func registerCTTRegistry(router *mux.Router) {
	router.HandleFunc("/v2/", handleRegistryBase).Methods("GET", "HEAD")
	router.HandleFunc("/v2/ctt/{name}/manifests/{reference}", handleRegistryManifest).Methods("GET", "HEAD")
	router.HandleFunc("/v2/ctt/{name}/blobs/{digest}", handleRegistryBlob).Methods("GET", "HEAD")
}
