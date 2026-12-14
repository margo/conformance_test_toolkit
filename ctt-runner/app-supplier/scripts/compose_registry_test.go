package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReleasedComposeComponents(t *testing.T) {
	for _, version := range []string{"0.33.0", "0.34.0"} {
		t.Run(version, func(t *testing.T) {
			dir := filepath.Join("testdata", "compose-registry")
			body, err := os.ReadFile(filepath.Join(dir, version+"-manifest.json"))
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]string{
				"0.33.0": "sha256:16b3f61fcd038129bba439e133818bb208604e9f7a2f57132c140564bdfeafa8",
				"0.34.0": "sha256:cdf8852066bb79dc71cf6f8ff0609556c284c1948077e074e1e29aa6aaa4bb34",
			}[version]
			if sha256Digest(body) != want {
				t.Fatal("published manifest fixture changed")
			}
			var m Manifest
			if err := json.Unmarshal(body, &m); err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/manifests/") {
					w.Header().Set("Content-Type", mediaTypeOCIManifest)
					w.Header().Set("Docker-Content-Digest", sha256Digest(body))
					w.Header().Set("Content-Length", fmt.Sprint(len(body)))
					w.Write(body)
					return
				}
				if strings.HasSuffix(r.URL.Path, m.Layers[0].Digest) {
					blob, err := os.ReadFile(filepath.Join(dir, version+"-"+strings.TrimPrefix(m.Layers[0].Digest, "sha256:")+".blob"))
					if err != nil {
						http.Error(w, "fixture unavailable", 500)
						return
					}
					w.Write(blob)
					return
				}
				w.WriteHeader(404)
			}))
			defer srv.Close()
			r := NewValidationReport()
			ValidateComposeRegistry(Component{Name: "iaiops", Properties: map[string]interface{}{"repository": "oci://" + strings.TrimPrefix(srv.URL, "http://") + "/compose", "revision": version}}, r)
			if (r.Status == "FAILED") != (version == "0.33.0") {
				t.Fatalf("report: %+v", r)
			}
			for _, entry := range r.Entries {
				if entry.Status == "NOT RUN" {
					t.Fatalf("unexpected skipped check: %+v", entry)
				}
			}
		})
	}
}

func composeTestArchive(t *testing.T, names ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range names {
		data := []byte("services: {}\n")
		h := &tar.Header{Name: name, Mode: 0644, Typeflag: tar.TypeReg, Size: int64(len(data))}
		if strings.HasSuffix(name, "/") {
			h.Typeflag = tar.TypeDir
			h.Size = 0
			data = nil
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func composeTestManifest(data []byte) Manifest {
	return Manifest{SchemaVersion: 2, MediaType: mediaTypeOCIManifest, ArtifactType: composeArtifactType,
		Layers: []Descriptor{{MediaType: composeLayerType, Digest: sha256Digest(data), Size: int64(len(data)), Annotations: map[string]string{
			"org.margo.component.type": "compose", "org.margo.component.version": "1.2.3",
		}}}}
}

func TestComposeManifestConstraints(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mutate   func(*Manifest)
		wantFail bool
	}{
		{"valid", func(m *Manifest) {}, false},
		{"docker-compose-publish", func(m *Manifest) {
			m.ArtifactType = "application/vnd.docker.compose.project"
			m.Layers[0].MediaType = "application/vnd.docker.compose.file+yaml"
		}, true},
		{"artifact-type", func(m *Manifest) { m.ArtifactType = "other" }, true},
		{"no-layer", func(m *Manifest) { m.Layers = nil }, true},
		{"two-layers", func(m *Manifest) { m.Layers = append(m.Layers, m.Layers[0]) }, true},
		{"wrong-layer-type", func(m *Manifest) { m.Layers[0].MediaType = "text/yaml" }, true},
		{"missing-annotations", func(m *Manifest) { m.Layers[0].Annotations = nil }, true},
		{"wrong-component-type", func(m *Manifest) { m.Layers[0].Annotations["org.margo.component.type"] = "helm" }, true},
		{"wrong-revision", func(m *Manifest) { m.Layers[0].Annotations["org.margo.component.version"] = "1.2.4" }, true},
		{"wrong-oci-version", func(m *Manifest) { m.Layers[0].Annotations["org.opencontainers.image.version"] = "1.2.4" }, true},
		{"matching-oci-version", func(m *Manifest) { m.Layers[0].Annotations["org.opencontainers.image.version"] = "1.2.3" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := composeTestManifest(nil)
			tc.mutate(&m)
			r := NewValidationReport()
			r.Check("MARGO-APP-REG-021", "manifest", "registry", composeArtifactType)
			validateComposeManifest(&m, "1.2.3", r)
			if (r.Status == "FAILED") != tc.wantFail {
				t.Fatalf("report: %+v", r)
			}
		})
	}
}

func TestComposeArchiveLayout(t *testing.T) {
	for _, tc := range []struct {
		name     string
		paths    []string
		wantFail bool
	}{
		{"valid", []string{"arbitrary-name/", "arbitrary-name/compose.yaml", "arbitrary-name/configs/example.txt"}, false},
		{"dot-prefix", []string{"./app/", "./app/compose.yaml"}, false},
		{"implicit-directory", []string{"arbitrary/compose.yaml"}, false},
		{"empty", nil, true},
		{"loose-compose", []string{"compose.yaml"}, true},
		{"two-roots", []string{"app/compose.yaml", "other/config.txt"}, true},
		{"missing-compose", []string{"app/readme"}, true},
		{"alternate-filename", []string{"app/docker-compose.yml"}, true},
		{"nested-compose", []string{"app/nested/compose.yaml"}, true},
		{"absolute", []string{"/app/compose.yaml"}, true},
		{"traversal", []string{"app/../compose.yaml"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateComposeArchive(composeTestArchive(t, tc.paths...))
			if (err != nil) != tc.wantFail {
				t.Fatalf("unexpected archive result: %v", err)
			}
		})
	}
	if err := validateComposeArchive([]byte("services: {}")); err == nil {
		t.Fatal("accepted plain YAML")
	}
	bad := composeTestArchive(t, "app/compose.yaml")
	bad[len(bad)-8] ^= 0xff
	if err := validateComposeArchive(bad); err == nil {
		t.Fatal("accepted corrupt gzip checksum")
	}
}

func TestComposeRegistryFetchAndIntegrity(t *testing.T) {
	for _, mode := range []string{"valid", "legacy", "corrupt-blob", "missing-blob", "resource-limit"} {
		t.Run(mode, func(t *testing.T) {
			data := composeTestArchive(t, "app/compose.yaml")
			m := composeTestManifest(data)
			if mode == "legacy" {
				m.ArtifactType = "application/vnd.docker.compose.project"
				m.Layers[0].MediaType = "application/vnd.docker.compose.file+yaml"
			}
			if mode == "resource-limit" {
				m.Layers[0].Size = maxComposeBlob + 1
			}
			body, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			var blobRequests int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.Contains(r.URL.Path, "/manifests/"):
					w.Header().Set("Content-Type", mediaTypeOCIManifest)
					w.Header().Set("Docker-Content-Digest", sha256Digest(body))
					w.Header().Set("Content-Length", fmt.Sprint(len(body)))
					w.Write(body)
				case strings.Contains(r.URL.Path, "/blobs/"):
					blobRequests++
					if mode == "missing-blob" {
						w.WriteHeader(404)
						return
					}
					copyData := append([]byte(nil), data...)
					if mode == "corrupt-blob" {
						copyData[0] ^= 0xff
					}
					w.Write(copyData)
				default:
					w.WriteHeader(404)
				}
			}))
			defer srv.Close()
			r := NewValidationReport()
			ValidateComposeRegistry(Component{Name: "fixture", Properties: map[string]interface{}{"repository": "oci://" + strings.TrimPrefix(srv.URL, "http://") + "/component", "revision": "1.2.3"}}, r)
			if mode == "valid" {
				if r.Status == "FAILED" || blobRequests != 1 {
					t.Fatalf("report %+v requests %d", r, blobRequests)
				}
			} else if mode == "resource-limit" {
				if r.Entries[len(r.Entries)-1].Status != "NOT RUN" || blobRequests != 0 {
					t.Fatalf("resource limit: %+v", r)
				}
			} else if r.Status != "FAILED" {
				t.Fatalf("accepted %s: %+v", mode, r)
			}
		})
	}
}

func TestComposeRevisionSemver(t *testing.T) {
	for _, v := range []string{"1.2.3", "0.0.0", "1.2.3-rc.1+build.01"} {
		if !isComposeSemver(v) {
			t.Errorf("rejected %s", v)
		}
	}
	for _, v := range []string{"v1.2.3", "1.2", "01.2.3", "1.2.3-01", "latest", ""} {
		if isComposeSemver(v) {
			t.Errorf("accepted %s", v)
		}
	}
}

func TestGitArchiveGlobalPAXHeader(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) []byte {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return out
	}
	run("init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services: {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run("add", "compose.yaml")
	run("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	data := run("archive", "--format=tar.gz", "--prefix=component/", "HEAD")
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	h, err := tar.NewReader(gz).Next()
	if err != nil || h.Typeflag != tar.TypeXGlobalHeader {
		t.Fatalf("expected real global PAX header: %v %v", h, err)
	}
	if err := validateComposeArchive(data); err != nil {
		t.Fatal(err)
	}
}

func TestComposeIndependentRequirementResults(t *testing.T) {
	for _, mode := range []string{"type", "version", "traversal", "filename", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			paths := []string{"app/compose.yaml"}
			if mode == "traversal" {
				paths = append(paths, "app/sub/../extra")
			}
			if mode == "filename" {
				paths = []string{"app/docker-compose.yml"}
			}
			data := composeTestArchive(t, paths...)
			m := composeTestManifest(data)
			if mode == "type" {
				m.Layers[0].Annotations["org.margo.component.type"] = "helm"
			}
			if mode == "version" {
				m.Layers[0].Annotations["org.margo.component.version"] = "1.2.4"
			}
			if mode == "legacy" {
				m.ArtifactType = "application/vnd.docker.compose.project"
				m.Layers[0].MediaType = "application/vnd.docker.compose.file+yaml"
			}
			body, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/manifests/") {
					w.Header().Set("Content-Type", mediaTypeOCIManifest)
					w.Write(body)
				} else {
					w.Write(data)
				}
			}))
			defer srv.Close()
			report := NewValidationReport()
			ValidateComposeRegistry(Component{Name: "fixture", Properties: map[string]interface{}{"repository": "oci://" + strings.TrimPrefix(srv.URL, "http://") + "/component", "revision": "1.2.3"}}, report)
			statuses := map[string]string{}
			for _, entry := range report.Entries {
				if !strings.Contains(entry.Field, "'fixture'") {
					t.Errorf("missing component title: %+v", entry)
				}
				if strings.Contains(entry.CRID, ",") {
					t.Errorf("grouped requirement: %+v", entry)
				}
				if entry.CRID != "" {
					if _, exists := statuses[entry.CRID]; exists {
						t.Errorf("duplicate: %s", entry.CRID)
					}
					statuses[entry.CRID] = entry.Status
				}
			}
			wantFails := map[string]bool{}
			switch mode {
			case "type":
				wantFails["038"] = true
			case "version":
				wantFails["039"] = true
			case "traversal":
				wantFails["036"] = true
			case "filename":
				wantFails["027"] = true
				wantFails["029"] = true
			case "legacy":
				wantFails["021"] = true
				wantFails["022"] = true
				wantFails["037"] = true
			}
			for id, status := range statuses {
				if (status == "FAIL") != wantFails[strings.TrimPrefix(id, "MARGO-APP-REG-")] {
					t.Errorf("%s: unexpected %s", id, status)
				}
				delete(wantFails, strings.TrimPrefix(id, "MARGO-APP-REG-"))
			}
			if len(wantFails) != 0 {
				t.Fatalf("missing failed requirements: %v", wantFails)
			}
		})
	}
}

func TestComposeRegistryTimeoutsAreNotConformanceFailures(t *testing.T) {
	for _, phase := range []string{"manifest-fetch", "manifest-read", "blob-fetch", "blob-read"} {
		t.Run(phase, func(t *testing.T) {
			data := composeTestArchive(t, "app/compose.yaml")
			m := composeTestManifest(data)
			body, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			stalledAt := make(chan struct{}, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				manifest := strings.Contains(r.URL.Path, "/manifests/")
				stalled := (manifest && strings.HasPrefix(phase, "manifest")) || (!manifest && strings.HasPrefix(phase, "blob"))
				if manifest {
					w.Header().Set("Content-Type", mediaTypeOCIManifest)
					w.Header().Set("Content-Length", fmt.Sprint(len(body)))
				} else {
					w.Header().Set("Content-Length", fmt.Sprint(len(data)))
				}
				if stalled {
					stalledAt <- struct{}{}
					if strings.HasSuffix(phase, "read") {
						w.WriteHeader(200)
						w.(http.Flusher).Flush()
					}
					<-r.Context().Done()
					return
				}
				if manifest {
					w.Write(body)
				} else {
					w.Write(data)
				}
			}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			report := NewValidationReport()
			validateComposeRegistry(ctx, Component{Name: "fixture", Properties: map[string]interface{}{"repository": "oci://" + strings.TrimPrefix(srv.URL, "http://") + "/component", "revision": "1.2.3"}}, report)
			select {
			case <-stalledAt:
			default:
				t.Fatal("request never reached the intended timeout phase")
			}
			if report.Status == "FAILED" {
				t.Fatalf("timeout failed conformance: %+v", report.Entries)
			}
			if len(report.Entries) == 0 || report.Entries[len(report.Entries)-1].Status != "NOT RUN" {
				t.Fatalf("missing NOT RUN: %+v", report.Entries)
			}
		})
	}
}

// Digest-valid malformed layers must report the format violation and all
// unavailable dependent checks, rather than silently omitting requirements.
func TestComposeUnreadableArchiveReport(t *testing.T) {
	for _, mode := range []string{"not-gzip", "not-tar", "bad-checksum"} {
		t.Run(mode, func(t *testing.T) {
			data := []byte("services: {}")
			if mode == "not-tar" {
				var buf bytes.Buffer
				gz := gzip.NewWriter(&buf)
				gz.Write(bytes.Repeat([]byte("x"), 1024))
				gz.Close()
				data = buf.Bytes()
			}
			if mode == "bad-checksum" {
				data = composeTestArchive(t, "app/compose.yaml")
				data[len(data)-8] ^= 0xff
			}
			body, err := json.Marshal(composeTestManifest(data))
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/manifests/") {
					w.Header().Set("Content-Type", mediaTypeOCIManifest)
					w.Write(body)
				} else {
					w.Write(data)
				}
			}))
			defer srv.Close()
			report := NewValidationReport()
			ValidateComposeRegistry(Component{Name: "unreadable", Properties: map[string]interface{}{"repository": "oci://" + strings.TrimPrefix(srv.URL, "http://") + "/component", "revision": "1.2.3"}}, report)
			counts := map[string]int{}
			archiveFail := 0
			formatRows := 0
			for _, entry := range report.Entries {
				if !strings.Contains(entry.Field, "'unreadable'") {
					t.Errorf("missing component: %+v", entry)
				}
				if entry.CRID == "MARGO-APP-REG-022" {
					formatRows++
				}
				if entry.Status == "FAIL" {
					if entry.CRID != "MARGO-APP-REG-022" {
						t.Errorf("unexpected failure: %+v", entry)
					}
					archiveFail++
				}
				switch entry.CRID {
				case "MARGO-APP-REG-025", "MARGO-APP-REG-027", "MARGO-APP-REG-029", "MARGO-APP-REG-035", "MARGO-APP-REG-036":
					counts[entry.CRID]++
					if entry.Status != "NOT RUN" {
						t.Errorf("unavailable check: %+v", entry)
					}
				}
			}
			if report.Status != "FAILED" || archiveFail != 1 || formatRows != 1 {
				t.Fatalf("missing REG-022 failure: %+v", report)
			}
			for _, id := range []string{"025", "027", "029", "035", "036"} {
				if counts["MARGO-APP-REG-"+id] != 1 {
					t.Errorf("missing or duplicate REG-%s: %+v", id, counts)
				}
			}
		})
	}
}
