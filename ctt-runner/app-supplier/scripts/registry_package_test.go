package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// lastEntry returns the last report row.
func lastEntry(t *testing.T, r *ValidationReport) ValidationEntry {

	t.Helper()

	if len(r.Entries) == 0 {
		t.Fatal("no report row")
	}

	return r.Entries[len(r.Entries)-1]
}

// stubRepository returns an ORAS repository for a stub registry.
func stubRepository(t *testing.T, handler http.HandlerFunc) *httptest.Server {

	t.Helper()

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	return srv
}

func TestTagListFormat(t *testing.T) {

	cases := []struct {
		name   string
		body   string
		status string
	}{
		{"conformant", `{"name":"apps/x","tags":["1.0.0"]}`, "PASS"},
		{"name missing", `{"tags":["1.0.0"]}`, "FAIL"},
		{"wrong name", `{"name":"other","tags":[]}`, "FAIL"},
		{"tags missing", `{"name":"apps/x"}`, "FAIL"},
		{"not JSON", `tags`, "FAIL"},
	}

	for _, c := range cases {

		t.Run(c.name, func(t *testing.T) {

			srv := stubRepository(t, func(w http.ResponseWriter, r *http.Request) {

				if r.URL.Path != "/v2/apps/x/tags/list" {
					http.NotFound(w, r)
					return
				}

				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(c.body))
			})

			repo, err := newRepository(strings.TrimPrefix(srv.URL, "http://") + "/apps/x:1.0.0")

			if err != nil {
				t.Fatal(err)
			}

			report := NewValidationReport()
			validateTagListFormat(repo, report)

			if got := lastEntry(t, report).Status; got != c.status {
				t.Fatalf("status %s, want %s (%s)", got, c.status, lastEntry(t, report).Remarks)
			}
		})
	}
}

func TestManifestPushedContentType(t *testing.T) {

	body := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","layers":[]}`)
	dgst := sha256Digest(body)

	cases := []struct {
		name        string
		contentType string
		status      string
	}{
		{"matching Content-Type", "application/vnd.oci.image.manifest.v1+json", "PASS"},
		{"other Content-Type", "application/octet-stream", "FAIL"},
	}

	for _, c := range cases {

		t.Run(c.name, func(t *testing.T) {

			srv := stubRepository(t, func(w http.ResponseWriter, r *http.Request) {

				if r.URL.Path != "/v2/apps/x/manifests/"+dgst {
					http.NotFound(w, r)
					return
				}

				w.Header().Set("Content-Type", c.contentType)
				w.Header().Set("Docker-Content-Digest", dgst)
				w.Write(body)
			})

			repo, err := newRepository(strings.TrimPrefix(srv.URL, "http://") + "/apps/x:1.0.0")

			if err != nil {
				t.Fatal(err)
			}

			manifest := &Manifest{SchemaVersion: 2, MediaType: "application/vnd.oci.image.manifest.v1+json"}

			report := NewValidationReport()
			validateManifestPushed(repo, body, manifest, report)

			if got := lastEntry(t, report).Status; got != c.status {
				t.Fatalf("status %s, want %s (%s)", got, c.status, lastEntry(t, report).Remarks)
			}
		})
	}
}

func TestResolveCapabilityType(t *testing.T) {

	cases := []struct {
		pointer string
		kind    string
		status  string
	}{
		{"/vendor", "string", "known"},
		{"/otelCollector", "boolean", "known"},
		{"/supportedRuntimes", "array[string]", "known"},
		{"/supportedRuntimes/0", "string", "known"},
		{"/supportedRuntimes/0/x", "", "invalid"},
		{"/peripherals", "array[object]", "known"},
		{"/cpus/0/cores", "number", "known"},
		{"/cpus/0", "object", "known"},
		{"/cpus/first/cores", "", "invalid"},
		{"/cpus/01/cores", "", "invalid"},
		{"/vendor/x", "", "invalid"},
		{"/customThing", "", "unknown"},
		{"/cpus/0/speed", "", "unknown"},
	}

	for _, c := range cases {

		kind, status := resolveCapabilityType(c.pointer)

		if kind != c.kind || status != c.status {
			t.Errorf("%q: got (%q, %q), want (%q, %q)", c.pointer, kind, status, c.kind, c.status)
		}
	}
}
