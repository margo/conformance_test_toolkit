package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// SemVer 2.0: numeric identifiers have no leading zeroes; no leading v.
var composeSemver = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-((0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(\.(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*))?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)

var errComposeLimit = errors.New("Compose validation resource limit exceeded")

func isComposeSemver(v string) bool { return composeSemver.MatchString(v) }

const (
	composeArtifactType = "application/vnd.org.margo.component.compose+json"
	composeLayerType    = "application/vnd.org.margo.component.compose.tar+gzip"
	maxComposeBlob      = 32 << 20
	maxComposeExpanded  = 256 << 20
)

// ValidateComposeRegistry checks the component itself, not just registry reachability.
// It never extracts or executes archive content. Compose semantics and referenced
// config/env/secret files are outside this structural check.
func ValidateComposeRegistry(c Component, report *ValidationReport) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	validateComposeRegistry(ctx, c, report)
}

func validateComposeRegistry(ctx context.Context, c Component, report *ValidationReport) {
	start := len(report.Entries)
	defer func() {
		for i := start; i < len(report.Entries); i++ {
			if !strings.Contains(report.Entries[i].Field, "'"+c.Name+"'") {
				report.Entries[i].Field = "Compose component '" + c.Name + "' " + report.Entries[i].Field
			}
		}
	}()
	repository, _ := c.Properties["repository"].(string)
	revision, _ := c.Properties["revision"].(string)
	ref := repository + ":" + revision
	report.Check("MARGO-APP-REG-021", "Compose component '"+c.Name+"' manifest", "registry", composeArtifactType+" at "+ref)
	repo, err := newRepository(ref)
	if err != nil {
		composeReadError(report, ref, err)
		return
	}
	desc, rc, err := repo.FetchReference(ctx, repo.Reference.Reference)
	if err != nil {
		composeReadError(report, ref, err)
		return
	}
	body, err := readComposeBounded(rc, 1<<20)
	rc.Close()
	if composeIncomplete(err) {
		report.Mark("NOT RUN", ref, err.Error())
		return
	}
	if err != nil || int64(len(body)) != desc.Size || sha256Digest(body) != desc.Digest.String() {
		report.Fail(ref, fmt.Sprintf("Manifest content could not be verified: %v", err))
		return
	}
	var manifest Manifest
	if err := json.Unmarshal(body, &manifest); err != nil {
		report.Fail(ref, "Invalid OCI manifest JSON: "+err.Error())
		return
	}
	layer, ok := validateComposeManifest(&manifest, revision, report)
	if !ok {
		return
	}
	// REG-022 includes both layer media type and readable tar+gzip content.
	// Replace the provisional manifest PASS with the archive result so the
	// same requirement cannot appear as both PASS and FAIL.
	for i, entry := range report.Entries[start:] {
		if entry.CRID == "MARGO-APP-REG-022" {
			report.Entries = append(report.Entries[:start+i], report.Entries[start+i+1:]...)
			break
		}
	}
	report.Check("MARGO-APP-REG-022", "Compose component '"+c.Name+"' archive", "registry", "Verified layer media type and digest; readable tar+gzip Compose Archive")
	dgst, err := digest.Parse(layer.Digest)
	if layer.Size > maxComposeBlob {
		report.Mark("NOT RUN", layer.Digest, "Archive exceeds the 32 MiB validation limit")
		return
	}
	if err != nil || layer.Size < 0 {
		report.Fail(layer.Digest, "Invalid layer digest or size")
		return
	}
	blob, err := repo.Blobs().Fetch(ctx, ocispec.Descriptor{MediaType: layer.MediaType, Digest: dgst, Size: layer.Size})
	if err != nil {
		composeReadError(report, ref, err)
		return
	}
	defer blob.Close()
	data, err := readComposeBounded(blob, maxComposeBlob)
	if composeIncomplete(err) {
		report.Mark("NOT RUN", layer.Digest, err.Error())
		return
	}
	if err != nil || int64(len(data)) != layer.Size || sha256Digest(data) != layer.Digest {
		report.Fail(layer.Digest, fmt.Sprintf("Archive digest/size verification failed: %v", err))
		return
	}
	facts, err := inspectComposeArchive(data)
	if err != nil {
		composeReadError(report, layer.Digest, err)
		for _, id := range []string{"025", "027", "029", "035", "036"} {
			report.Check("MARGO-APP-REG-"+id, "archive prerequisite unavailable", "archive", "Requires a readable tar+gzip Compose Archive")
			report.Mark("NOT RUN", layer.Digest, "Archive could not be inspected; no layout or path conclusion is available.")
		}
		return
	}
	report.Pass(layer.Digest, "Verified archive digest and gzip/tar integrity.")
	for _, rule := range []struct {
		id, title string
		ok        bool
	}{
		{"025", "single top-level directory", facts.singleRoot},
		{"027", "top-level regular compose.yaml", facts.compose},
		{"029", "Compose filename is compose.yaml", facts.compose},
		{"035", "no absolute entry paths", !facts.absolute},
		{"036", "no traversal entry paths", !facts.traversal},
	} {
		report.Check("MARGO-APP-REG-"+rule.id, rule.title, "archive", rule.title)
		if rule.ok {
			report.Pass(layer.Digest, "Requirement satisfied.")
		} else {
			report.Fail(layer.Digest, "Requirement not satisfied.")
		}
	}

}

func validateComposeManifest(m *Manifest, revision string, report *ValidationReport) (Descriptor, bool) {
	if m.SchemaVersion != 2 || m.MediaType != mediaTypeOCIManifest || m.ArtifactType != composeArtifactType {
		report.Fail(m.ArtifactType, "Expected OCI image manifest v2 with artifactType "+composeArtifactType+"; docker compose publish artifacts are incompatible.")
	} else {
		report.Pass(m.ArtifactType, "Margo Compose component artifact type.")
	}
	report.Check("MARGO-APP-REG-037", "Docker Compose publish format", "manifest", "No Docker Compose publish artifact")
	legacy := m.ArtifactType == "application/vnd.docker.compose.project"
	for _, layer := range m.Layers {
		legacy = legacy || layer.MediaType == "application/vnd.docker.compose.file+yaml"
	}
	if legacy {
		report.Fail(m.ArtifactType, "Docker Compose publish format is forbidden.")
	} else if m.ArtifactType == composeArtifactType {
		report.Pass(m.ArtifactType, "No forbidden format observed; publisher command history is not attested.")
	} else {
		report.Mark("NOT RUN", m.ArtifactType, "Unrecognized artifact format; publishing workflow cannot be determined.")
	}
	report.Check("MARGO-APP-REG-022", "Compose component layer", "manifest", "Exactly one layer of mediaType "+composeLayerType)
	if len(m.Layers) != 1 {
		report.Fail(fmt.Sprint(len(m.Layers)), "Expected exactly one Compose Archive layer")
		return Descriptor{}, false
	}
	layer := m.Layers[0]
	if layer.MediaType != composeLayerType {
		report.Fail(layer.MediaType, "Expected "+composeLayerType)
		return Descriptor{}, false
	}
	report.Pass(layer.MediaType, "Single Compose Archive layer.")
	a := layer.Annotations
	for _, rule := range []struct {
		id, title string
		ok        bool
	}{
		{"023", "required layer annotations", a["org.margo.component.type"] != "" && a["org.margo.component.version"] != ""},
		{"038", "component type annotation", a["org.margo.component.type"] == "compose"},
		{"039", "component SemVer matches revision", a["org.margo.component.version"] == revision && isComposeSemver(revision)},
	} {
		report.Check("MARGO-APP-REG-"+rule.id, rule.title, "manifest", rule.title)
		if rule.ok {
			report.Pass(revision, "Requirement satisfied.")
		} else {
			report.Fail(fmt.Sprint(a), "Requirement not satisfied.")
		}
	}
	report.Check("MARGO-APP-REG-024", "Optional OCI version annotation", "manifest", "org.opencontainers.image.version equals org.margo.component.version when present")
	if v, exists := a["org.opencontainers.image.version"]; exists && v != a["org.margo.component.version"] {
		report.Fail(v, "OCI version annotation differs from Margo component version.")
	} else {
		report.Pass(a["org.opencontainers.image.version"], "Optional version annotation is absent or matches.")
	}
	return layer, true
}

func readComposeBounded(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%w: content exceeds %d bytes", errComposeLimit, limit)
	}
	return b, err
}

// Incomplete transport or bounded validation is not evidence of non-conformance.
func composeIncomplete(err error) bool {
	var timeout net.Error
	return errors.Is(err, errComposeLimit) || errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout())
}
func composeReadError(report *ValidationReport, actual string, err error) {
	if composeIncomplete(err) {
		report.Mark("NOT RUN", actual, err.Error())
	} else {
		report.Fail(actual, err.Error())
	}
}

type composeArchiveFacts struct{ singleRoot, compose, absolute, traversal bool }

func inspectComposeArchive(data []byte) (composeArchiveFacts, error) {
	facts := composeArchiveFacts{singleRoot: true}
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return facts, fmt.Errorf("not a gzip archive: %w", err)
	}
	defer gz.Close()
	limited := &io.LimitedReader{R: gz, N: maxComposeExpanded + 1}
	tr := tar.NewReader(limited)
	roots := map[string]bool{}
	for count := 0; ; count++ {
		h, err := tr.Next()
		if limited.N <= 0 {
			return facts, fmt.Errorf("%w: archive exceeds 256 MiB expanded", errComposeLimit)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return facts, fmt.Errorf("invalid tar archive: %w", err)
		}
		if count >= 10000 {
			return facts, fmt.Errorf("%w: archive exceeds 10000 entries", errComposeLimit)
		}
		// Global PAX records describe the archive; they are not filesystem entries.
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name := strings.TrimSuffix(h.Name, "/")
		facts.absolute = facts.absolute || path.IsAbs(name)
		parts := strings.Split(name, "/")
		for _, part := range parts {
			if part == ".." {
				facts.traversal = true
			}
		}
		parts = strings.Split(path.Clean(name), "/")
		if name == "" || strings.Contains(name, "\\") || parts[0] == "." || parts[0] == "" || (len(parts) == 1 && h.Typeflag != tar.TypeDir) {
			facts.singleRoot = false
		}
		roots[parts[0]] = true
		if len(parts) == 2 && parts[1] == "compose.yaml" && h.Typeflag == tar.TypeReg {
			facts.compose = true
		}
	}
	if _, err := io.Copy(io.Discard, limited); err != nil {
		return facts, fmt.Errorf("invalid gzip stream: %w", err)
	}
	if limited.N <= 0 {
		return facts, fmt.Errorf("%w: archive exceeds 256 MiB expanded", errComposeLimit)
	}
	facts.singleRoot = facts.singleRoot && len(roots) == 1
	return facts, nil
}

func validateComposeArchive(data []byte) error {
	facts, err := inspectComposeArchive(data)
	if err != nil {
		return err
	}
	if !facts.singleRoot || !facts.compose || facts.absolute || facts.traversal {
		return errors.New("invalid Compose archive layout or entry path")
	}
	return nil
}
