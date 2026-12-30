package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/santhosh-tekuri/jsonschema/v5"
	"gopkg.in/yaml.v3"
	"oras.land/oras-go/v2/registry/remote"
)

// Media types and annotation keys of a Margo Compose Archive
// (application-registry.md, "Compose Component Registry").
const (
	artifactTypeCompose = "application/vnd.org.margo.component.compose+json"
	mediaTypeCompose    = "application/vnd.org.margo.component.compose.tar+gzip"

	// docker compose publish (Docker Compose 2.34.0+) produces these.
	artifactTypeDockerCompose = "application/vnd.docker.compose.project"
	mediaTypeDockerPrefix     = "application/vnd.docker.compose"

	annotationComponentType    = "org.margo.component.type"
	annotationComponentVersion = "org.margo.component.version"
	annotationImageVersion     = "org.opencontainers.image.version"
	annotationImageAuthors     = "org.opencontainers.image.authors"
	annotationImageDescription = "org.opencontainers.image.description"

	// Limits for reading a Compose Archive in memory. Reaching one is not
	// evidence of non-conformance, so the archive checks are NOT RUN.
	maxComposeArchive   = 64 << 20  // downloaded (compressed) archive
	maxComposeFile      = 8 << 20   // one file kept for inspection
	maxComposeExpanded  = 256 << 20 // all entries, uncompressed
	maxComposeEntries   = 10000     // tar entries
	composeFetchTimeout = 30 * time.Second
)

// errComposeLimit marks an archive the CTT did not read to the end because
// it reached one of the limits above.
var errComposeLimit = errors.New("Compose Archive validation limit reached")

// composeSpecSchema is the Compose Specification JSON schema, pinned to
// compose-spec/compose-spec commit 6b3a2a93e77c30ded1aa8264307e74d1208a6eae
// (2026-11-17), file schema/compose-spec.json.
//
//go:embed compose-spec.json
var composeSpecSchema []byte

const composeSpecVersion = "compose-spec 6b3a2a9 (2026-11-17)"

// semverTag is SemVer 2.0 without a leading v, with the build metadata
// separator + stored as _ (an OCI tag cannot hold +).
var semverTag = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-((?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*)(?:\.(?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*))*))?(?:_([0-9a-zA-Z-]+(?:\.[0-9a-zA-Z-]+)*))?$`)

// semverPlain is the same, with the build metadata separator +.
var semverPlain = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-((?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*)(?:\.(?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*))*))?(?:[+_]([0-9a-zA-Z-]+(?:\.[0-9a-zA-Z-]+)*))?$`)

var windowsAbsolute = regexp.MustCompile(`^[A-Za-z]:[\\/]`)

// composeRow adds one report row for a Compose component.
func composeRow(
	report *ValidationReport,
	crID string,
	field string,
	component string,
	expected string,
) {

	check(report, crID, fmt.Sprintf("%s (%s)", field, component), "compose", expected)
}

// ValidateComposeComponents checks every Compose component the Application
// Description references: its OCI manifest and annotations, and the content of
// its Compose Archive.
func ValidateComposeComponents(
	app *ApplicationDescription,
	report *ValidationReport,
) {

	found := false

	for _, profile := range app.DeploymentProfile {

		if profile.Type != "compose" {
			continue
		}

		for _, component := range profile.Components {

			found = true
			validateComposeComponent(component, report)
		}
	}

	if !found {
		return
	}

	check(report, "MARGO-APP-REG-045", "Compose Archive push tool (oras push)", "declared", "oras push is RECOMMENDED")
	report.Mark("INFO", "-", "Declared (optional): the tool that pushed the Compose Archive cannot be observed in the registry.")

	check(report, "MARGO-APP-REG-047", "Compose Archive push tool (any OCI tool)", "declared", "Any OCI-compliant push tool MAY be used")
	report.Mark("INFO", "-", "Declared (optional): any OCI-compliant push tool is allowed; nothing to judge.")
}

func validateComposeComponent(
	component Component,
	report *ValidationReport,
) {

	name := component.Name
	repository, _ := component.Properties["repository"].(string)
	revision, _ := component.Properties["revision"].(string)

	//--------------------------------------------------
	// MARGO-APP-REG-020: stored in an OCI registry,
	// referenced by oci:// repository and SemVer tag
	//--------------------------------------------------

	composeRow(report, "MARGO-APP-REG-020", "Component Registry reference", name,
		"repository is an oci:// URI, revision a SemVer 2.0 OCI tag, and the manifest resolves")

	var problems []string

	if !strings.HasPrefix(repository, schemeOCI) {
		problems = append(problems, fmt.Sprintf("repository %q is not an oci:// URI", repository))
	}

	if !semverTag.MatchString(revision) {
		problems = append(problems, fmt.Sprintf("revision %q is not a SemVer 2.0 tag (no leading v; build metadata + stored as _)", revision))
	}

	if len(problems) > 0 {

		fail(report, strings.Join(problems, "; "),
			"Compose components MUST be stored in an OCI-compliant Component Registry and referenced by repository (an oci:// URI) and revision (an OCI tag matching SemVer 2.0).")

		notRunCompose(report, name, "the component reference is not valid")

		return
	}

	ref := strings.TrimPrefix(repository, schemeOCI) + ":" + revision

	repo, err := newRepository(ref)

	var body []byte

	if err == nil {
		body, err = fetchManifest(repo)
	}

	if err != nil {

		fail(report, ref, fmt.Sprintf("The manifest of %s could not be retrieved: %v", ref, err))
		notRunCompose(report, name, "the manifest could not be retrieved")

		return
	}

	pass(report, ref, "The Compose component is in an OCI registry and referenced by oci:// repository and SemVer tag.")

	var manifest Manifest

	if err := json.Unmarshal(body, &manifest); err != nil {
		notRunCompose(report, name, "the manifest is not JSON: "+err.Error())
		return
	}

	layer := validateComposeManifest(&manifest, name, report)

	validateComposeAnnotations(&manifest, layer, name, revision, report)

	//--------------------------------------------------
	// The Compose Archive
	//--------------------------------------------------

	if layer == nil {
		notRunArchive(report, name, "the manifest has no Compose Archive layer")
		return
	}

	data, err := fetchComposeArchive(repo, *layer)

	if err != nil {
		notRunArchive(report, name, err.Error())
		return
	}

	archive, err := readComposeArchive(data)

	if errors.Is(err, errComposeLimit) {
		notRunArchive(report, name, err.Error())
		return
	}

	if err != nil {
		// The layer is declared as tar+gzip but cannot be read as one: the
		// REG-018 row of this component becomes a FAIL.
		failComposeRow(report, "MARGO-APP-REG-018", name, err.Error(),
			"The layer is declared as "+mediaTypeCompose+" but is not a readable gzip-compressed tar archive.")
		notRunArchive(report, name, "the Compose Archive cannot be read")
		return
	}

	validateArchiveLayout(archive, name, report)
	validateComposeFile(archive, name, report)
}

// validateComposeManifest checks the OCI image manifest of a Compose component
// and returns its Compose Archive layer (nil when there is none).
func validateComposeManifest(
	manifest *Manifest,
	name string,
	report *ValidationReport,
) *Descriptor {

	// REG-017 / REG-021: artifactType.
	composeRow(report, "MARGO-APP-REG-017", "Compose manifest artifactType", name, artifactTypeCompose)

	if manifest.ArtifactType == artifactTypeCompose {
		pass(report, manifest.ArtifactType, "The manifest is marked as a Margo Compose Archive.")
	} else {
		fail(report, orMissing(manifest.ArtifactType), "The OCI image manifest of a Margo Compose Archive MUST use artifactType "+artifactTypeCompose+".")
	}

	// MARGO-APP-REG-021 states the same requirement for a Compose component.
	report.RepeatLast("MARGO-APP-REG-021")

	var layer *Descriptor

	for i := range manifest.Layers {

		if manifest.Layers[i].MediaType == mediaTypeCompose {
			layer = &manifest.Layers[i]
			break
		}
	}

	var types []string

	for _, l := range manifest.Layers {
		types = append(types, l.MediaType)
	}

	// REG-018: the Compose Archive layer uses the Margo media type.
	composeRow(report, "MARGO-APP-REG-018", "Compose Archive layer media type", name, mediaTypeCompose)

	if layer != nil {
		pass(report, mediaTypeCompose, "The Compose Archive layer uses the Margo media type.")
	} else {
		fail(report, fmt.Sprintf("%d layer(s): %s", len(manifest.Layers), strings.Join(types, ", ")),
			"The layer blob of a Margo Compose Archive MUST use mediaType "+mediaTypeCompose+".")
	}

	// REG-022: exactly one layer, and it is the Compose Archive.
	composeRow(report, "MARGO-APP-REG-022", "Compose Archive layer", name, "Exactly one layer, mediaType "+mediaTypeCompose)

	if len(manifest.Layers) == 1 && layer != nil {
		pass(report, mediaTypeCompose, "The manifest has a single Compose Archive layer.")
	} else {
		fail(report, fmt.Sprintf("%d layer(s): %s", len(manifest.Layers), strings.Join(types, ", ")),
			"The OCI image manifest of a Compose component MUST have a single layer blob with mediaType "+mediaTypeCompose+".")
	}

	// REG-037: not published with docker compose publish.
	composeRow(report, "MARGO-APP-REG-037", "Not published with docker compose publish", name, "No "+artifactTypeDockerCompose+" artifactType or Docker Compose layers")

	var docker []string

	if manifest.ArtifactType == artifactTypeDockerCompose {
		docker = append(docker, "artifactType "+manifest.ArtifactType)
	}

	for _, t := range types {

		if strings.HasPrefix(t, mediaTypeDockerPrefix) {
			docker = append(docker, "layer "+t)
		}
	}

	if len(docker) > 0 {
		fail(report, strings.Join(dedupe(docker), "; "),
			"docker compose publish MUST NOT be used to publish Margo Compose components; push the Compose Archive with an OCI tool such as oras push.")
	} else {
		pass(report, "OCI artifact", "The component was not published with docker compose publish.")
	}

	return layer
}

// validateComposeAnnotations checks the annotations of the Compose Archive
// layer descriptor.
func validateComposeAnnotations(
	manifest *Manifest,
	layer *Descriptor,
	name string,
	revision string,
	report *ValidationReport,
) {

	if layer == nil {

		for _, id := range []string{"MARGO-APP-REG-023", "MARGO-APP-REG-038", "MARGO-APP-REG-039", "MARGO-APP-REG-024", "MARGO-APP-REG-041", "MARGO-APP-REG-042", "MARGO-APP-REG-043", "MARGO-APP-REG-044"} {
			composeRow(report, id, "Compose layer annotations", name, "-")
			report.Mark("NOT RUN", "-", "The manifest has no Compose Archive layer.")
		}

		return
	}

	ann := layer.Annotations

	if ann == nil {
		ann = map[string]string{}
	}

	// REG-023: the Margo annotations are on the layer descriptor.
	composeRow(report, "MARGO-APP-REG-023", "Margo annotations on the layer descriptor", name,
		annotationComponentType+" and "+annotationComponentVersion+" on the layer")

	var missing, onManifest []string

	for _, key := range []string{annotationComponentType, annotationComponentVersion} {

		if _, ok := ann[key]; ok {
			continue
		}

		missing = append(missing, key)

		if _, ok := manifestAnnotations(manifest)[key]; ok {
			onManifest = append(onManifest, key)
		}
	}

	switch {

	case len(onManifest) > 0:

		fail(report, "on the manifest: "+strings.Join(onManifest, ", "),
			"The Margo Compose annotations MUST be set on the layer descriptor. `oras push --annotation` writes manifest annotations; use `--annotation-file` with the archive file name as the key.")

	case len(missing) > 0:

		fail(report, "missing: "+strings.Join(missing, ", "),
			"The Margo Compose annotations MUST be set on the layer descriptor when a Compose Archive is pushed.")

	default:

		pass(report, "on the layer", "The Margo Compose annotations are set on the layer descriptor.")
	}

	// REG-038: org.margo.component.type is compose.
	composeRow(report, "MARGO-APP-REG-038", annotationComponentType, name, "REQUIRED, value compose")

	if v, ok := ann[annotationComponentType]; ok && v == "compose" {
		pass(report, v, "The component type annotation is compose.")
	} else {
		fail(report, annotationValue(ann, annotationComponentType), "The "+annotationComponentType+" annotation is REQUIRED on the Compose Archive layer, and its value MUST be compose.")
	}

	// REG-039: org.margo.component.version is SemVer, matches the tag and revision.
	composeRow(report, "MARGO-APP-REG-039", annotationComponentVersion, name, "REQUIRED, SemVer 2.0 without a leading v, equal to the OCI tag and revision "+revision)

	version, ok := ann[annotationComponentVersion]

	switch {

	case !ok:
		fail(report, "(missing)", "The "+annotationComponentVersion+" annotation is REQUIRED on the Compose Archive layer.")

	case !semverPlain.MatchString(version):
		fail(report, version, "The "+annotationComponentVersion+" annotation MUST be SemVer 2.0 without a leading v.")

	case strings.ReplaceAll(version, "+", "_") != revision:
		fail(report, version, fmt.Sprintf("The %s annotation MUST match the OCI tag and ComponentProperties.revision (%s).", annotationComponentVersion, revision))

	default:
		pass(report, version, "The component version annotation matches the OCI tag and revision.")
	}

	// REG-024: org.opencontainers.image.version equals the component version when set.
	composeRow(report, "MARGO-APP-REG-024", annotationImageVersion, name, "Equal to "+annotationComponentVersion+" when set")

	if iv, ok := ann[annotationImageVersion]; !ok {
		report.Mark("N/A", "-", annotationImageVersion+" is not set on the layer.")
	} else if iv != version {
		fail(report, iv, fmt.Sprintf("%s MUST equal %s (%s) when set.", annotationImageVersion, annotationComponentVersion, orMissing(version)))
	} else {
		pass(report, iv, annotationImageVersion+" equals "+annotationComponentVersion+".")
	}

	// REG-041: org.opencontainers.image.title is RECOMMENDED.
	composeRow(report, "MARGO-APP-REG-041", annotationTitle, name, "RECOMMENDED on the layer")

	if t, ok := ann[annotationTitle]; ok {
		pass(report, t, "The layer has a title. ORAS also uses it as the file name.")
	} else {
		report.Mark("WARN", "(missing)", annotationTitle+" is RECOMMENDED on the Compose Archive layer.")
	}

	// REG-042 / 043 / 044: authors, description, version are RECOMMENDED.
	for _, rec := range []struct{ id, key string }{
		{"MARGO-APP-REG-042", annotationImageAuthors},
		{"MARGO-APP-REG-043", annotationImageDescription},
		{"MARGO-APP-REG-044", annotationImageVersion},
	} {

		composeRow(report, rec.id, rec.key, name, "RECOMMENDED on the layer")

		if v, ok := ann[rec.key]; ok {
			pass(report, v, rec.key+" is set on the layer.")
		} else if v, ok := manifestAnnotations(manifest)[rec.key]; ok {
			report.Mark("WARN", "on the manifest: "+v, rec.key+" is set on the manifest; rc.3 recommends it on the layer descriptor.")
		} else {
			report.Mark("WARN", "(missing)", rec.key+" is RECOMMENDED on the Compose Archive layer.")
		}
	}
}

// manifestAnnotations returns the annotations of the manifest itself.
func manifestAnnotations(
	manifest *Manifest,
) map[string]string {

	return manifest.Annotations
}

func annotationValue(
	ann map[string]string,
	key string,
) string {

	if v, ok := ann[key]; ok {
		return v
	}

	return "(missing)"
}

// notRunCompose marks the remaining manifest, annotation and archive rows of a
// component NOT RUN.
func notRunCompose(
	report *ValidationReport,
	name string,
	reason string,
) {

	notRunComposeRows(report, []string{
		"MARGO-APP-REG-017", "MARGO-APP-REG-018", "MARGO-APP-REG-021", "MARGO-APP-REG-022",
		"MARGO-APP-REG-023", "MARGO-APP-REG-024", "MARGO-APP-REG-037", "MARGO-APP-REG-038",
		"MARGO-APP-REG-039", "MARGO-APP-REG-041", "MARGO-APP-REG-042", "MARGO-APP-REG-043",
		"MARGO-APP-REG-044",
	}, "Compose manifest and annotations", name, reason)

	notRunArchive(report, name, reason)
}

// notRunArchive marks the archive rows of a component NOT RUN.
func notRunArchive(
	report *ValidationReport,
	name string,
	reason string,
) {

	notRunComposeRows(report, []string{
		"MARGO-APP-REG-025", "MARGO-APP-REG-026", "MARGO-APP-REG-027", "MARGO-APP-REG-028",
		"MARGO-APP-REG-029", "MARGO-APP-REG-030", "MARGO-APP-REG-031", "MARGO-APP-REG-032",
		"MARGO-APP-REG-033", "MARGO-APP-REG-034", "MARGO-APP-REG-035", "MARGO-APP-REG-036",
		"MARGO-APP-REG-040", "MARGO-APP-REG-046",
	}, "Compose Archive content", name, reason)
}

// fetchComposeArchive downloads the Compose Archive blob with a size limit and
// verifies its digest.
func fetchComposeArchive(
	repo *remote.Repository,
	layer Descriptor,
) ([]byte, error) {

	if layer.Size > maxComposeArchive {
		return nil, fmt.Errorf("%w: the Compose Archive is %d bytes; the CTT reads at most %d", errComposeLimit, layer.Size, maxComposeArchive)
	}

	dgst, err := digest.Parse(layer.Digest)

	if err != nil {
		return nil, fmt.Errorf("invalid layer digest %q", layer.Digest)
	}

	ctx, cancel := context.WithTimeout(context.Background(), composeFetchTimeout)
	defer cancel()

	rc, err := repo.Blobs().Fetch(
		ctx,
		ocispec.Descriptor{MediaType: layer.MediaType, Digest: dgst, Size: layer.Size},
	)

	if err != nil {
		return nil, fmt.Errorf("the Compose Archive blob could not be retrieved: %v", err)
	}

	defer rc.Close()

	data, err := io.ReadAll(io.LimitReader(rc, maxComposeArchive+1))

	if err != nil {
		return nil, err
	}

	if sha256Digest(data) != layer.Digest {
		return nil, fmt.Errorf("the Compose Archive blob does not match its digest %s", layer.Digest)
	}

	return data, nil
}

// archiveEntry is one tar entry of a Compose Archive.
type archiveEntry struct {
	raw      string // the name as stored in the archive
	name     string // without a leading ./ or a trailing /
	typeflag byte
	linkname string
}

// composeArchive is a Compose Archive read in memory.
type composeArchive struct {
	entries []archiveEntry
	files   map[string][]byte // regular files by name
	dirs    map[string]bool   // directories, stated or implied by a file
}

// readComposeArchive reads a gzip-compressed tar in memory. Nothing is written
// to disk, so a hostile archive cannot escape before it is judged.
func readComposeArchive(
	data []byte,
) (*composeArchive, error) {

	gz, err := gzip.NewReader(bytes.NewReader(data))

	if err != nil {
		return nil, err
	}

	defer gz.Close()

	// Counts the uncompressed bytes of all entries, including the ones
	// tar.Reader skips, so a small archive cannot expand without limit.
	expanded := &io.LimitedReader{R: gz, N: maxComposeExpanded + 1}
	tr := tar.NewReader(expanded)
	entries := 0

	a := &composeArchive{
		files: map[string][]byte{},
		dirs:  map[string]bool{},
	}

	for {

		h, err := tr.Next()

		if expanded.N <= 0 {
			return nil, fmt.Errorf("%w: the archive expands to more than %d MiB", errComposeLimit, maxComposeExpanded>>20)
		}

		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return nil, err
		}

		entries++
		if entries > maxComposeEntries {
			return nil, fmt.Errorf("%w: the archive has more than %d entries", errComposeLimit, maxComposeEntries)
		}

		// A pax global header (git archive writes one) is metadata, not an entry.
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}

		name := strings.TrimSuffix(strings.TrimPrefix(h.Name, "./"), "/")

		if name == "" || name == "." {
			continue
		}

		a.entries = append(a.entries, archiveEntry{raw: h.Name, name: name, typeflag: h.Typeflag, linkname: h.Linkname})
		switch h.Typeflag {

		case tar.TypeDir:
			a.dirs[name] = true

		case tar.TypeReg:

			if h.Size > maxComposeFile {
				return nil, fmt.Errorf(
					"%w: file %q exceeds maximum allowed size of %d MiB",
					errComposeLimit,
					name,
					maxComposeFile>>20,
				)
			}

			content, err := io.ReadAll(io.LimitReader(tr, maxComposeFile))

			if err != nil {
				return nil, err
			}

			a.files[name] = content
		}

		for d := path.Dir(name); d != "." && d != "/" && d != ""; d = path.Dir(d) {
			a.dirs[d] = true
		}
	}

	return a, nil
}

// topLevel returns the first path segment of every entry.
func (a *composeArchive) topLevel() []string {

	seen := map[string]bool{}

	var tops []string

	for _, e := range a.entries {

		top := strings.SplitN(e.name, "/", 2)[0]

		if top == "" {
			top = "/" // an absolute entry name
		}

		if !seen[top] {
			seen[top] = true
			tops = append(tops, top)
		}
	}

	sort.Strings(tops)

	return tops
}

// within reports whether p (cleaned, relative to the archive root) is inside top.
func within(
	p string,
	top string,
) bool {

	return strings.HasPrefix(p, top+"/")
}

// normalizeArchivePath converts Windows-style separators to POSIX
// separators and cleans the archive path.
func normalizeArchivePath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimPrefix(p, "./")
	return path.Clean(p)
}

// isAbsoluteArchivePath checks both POSIX and Windows absolute paths.
func isAbsoluteArchivePath(p string) bool {
	p = normalizeArchivePath(p)
	return path.IsAbs(p) || windowsAbsolute.MatchString(p)
}

// validateArchiveLayout checks the tar entries of a Compose Archive:
// security constraints (REG-033..036) and directory layout (REG-025, 027,
// 029, 040, 046).
func validateArchiveLayout(
	a *composeArchive,
	name string,
	report *ValidationReport,
) {

	tops := a.topLevel()

	top := ""

	if len(tops) == 1 {
		top = tops[0]
	}

	var absolute, traversal, symlinks, hardlinks []string

	for _, e := range a.entries {
		if isAbsoluteArchivePath(e.raw) {
			absolute = append(absolute, e.raw)
		}

		for _, seg := range strings.FieldsFunc(e.raw, func(r rune) bool { return r == '/' || r == '\\' }) {

			if seg == ".." {
				traversal = append(traversal, e.raw)
				break
			}
		}
		normalizedName := normalizeArchivePath(e.name)
		entryTop := strings.SplitN(normalizedName, "/", 2)[0]

		switch e.typeflag {

		case tar.TypeSymlink:

			target := normalizeArchivePath(
				path.Join(
					path.Dir(normalizedName),
					normalizeArchivePath(e.linkname),
				),
			)

			inside := target == entryTop || within(target, entryTop)

			if isAbsoluteArchivePath(e.linkname) || !inside {
				symlinks = append(
					symlinks,
					fmt.Sprintf("%s -> %s", e.raw, e.linkname),
				)
			}

		case tar.TypeLink:

			target := normalizeArchivePath(e.linkname)

			inside := target == entryTop || within(target, entryTop)

			if isAbsoluteArchivePath(e.linkname) || !inside {
				hardlinks = append(
					hardlinks,
					fmt.Sprintf("%s => %s", e.raw, e.linkname),
				)
			}
		}
	}

	securityRow := func(id, field, expected string, found []string, rule string) {

		composeRow(report, id, field, name, expected)

		if len(found) > 0 {
			fail(report, strings.Join(found, ", "), rule)
		} else {
			pass(report, fmt.Sprintf("%d entries", len(a.entries)), "No archive entry breaks this rule.")
		}
	}

	securityRow("MARGO-APP-REG-035", "Absolute paths", "No entry name is an absolute path", absolute,
		"Absolute paths MUST NOT appear in Compose Archive entries.")

	securityRow("MARGO-APP-REG-036", "Path traversal", "No entry name contains ../", traversal,
		"File names in a Compose Archive MUST NOT contain path traversal sequences (../).")

	securityRow("MARGO-APP-REG-033", "Symlinks", "Every symlink targets a path inside the top-level directory", symlinks,
		"Symlinks in a Compose Archive MUST NOT target paths outside the top-level directory.")

	securityRow("MARGO-APP-REG-034", "Hard links", "Every hard link references a path inside the top-level directory", hardlinks,
		"Hard links in a Compose Archive MUST NOT reference paths outside the top-level directory.")

	// REG-025: exactly one top-level directory.
	composeRow(report, "MARGO-APP-REG-025", "One top-level directory", name, "Exactly one top-level directory, no top-level files")

	switch {

	case len(tops) == 0:
		fail(report, "empty archive", "A Compose Archive MUST contain exactly one top-level directory.")

	case len(tops) > 1:
		fail(report, strings.Join(tops, ", "), "A Compose Archive MUST contain exactly one top-level directory.")

	case !a.dirs[top]:
		fail(report, top+" (a file)", "A Compose Archive MUST contain exactly one top-level directory.")

	default:
		pass(report, top+"/", "The archive has exactly one top-level directory.")
	}

	// REG-027: top-level directory contains compose.yaml.
	composeRow(report, "MARGO-APP-REG-027", "compose.yaml in the top-level directory", name, "<top>/compose.yaml is a file")

	if _, ok := a.files[top+"/compose.yaml"]; top != "" && ok {
		pass(report, top+"/compose.yaml", "The top-level directory contains compose.yaml.")
	} else {
		fail(report, "(missing)", "The top-level directory of a Compose Archive MUST contain a file named compose.yaml.")
	}

	// REG-029: no other Compose file name.
	composeRow(report, "MARGO-APP-REG-029", "Compose file name", name, "compose.yaml; not compose.yml, docker-compose.yaml or docker-compose.yml")

	var wrong []string

	for _, alt := range []string{"compose.yml", "docker-compose.yaml", "docker-compose.yml"} {

		for _, dir := range tops {

			if _, ok := a.files[dir+"/"+alt]; ok {
				wrong = append(wrong, dir+"/"+alt)
			}
		}
	}

	if len(wrong) > 0 {
		fail(report, strings.Join(wrong, ", "), "The Compose file MUST be named compose.yaml; compose.yml, docker-compose.yaml and docker-compose.yml are not valid.")
	} else {
		pass(report, "no other name", "None of compose.yml, docker-compose.yaml or docker-compose.yml is used. The presence of compose.yaml is judged by REG-027.")
	}

	// REG-040: top-level directory name SHOULD match the component name.
	composeRow(report, "MARGO-APP-REG-040", "Top-level directory name", name, "Equal to the component name "+name)

	switch {
	case top == "":
		report.Mark("NOT RUN", "-", "The archive does not have exactly one top-level directory.")
	case top == name:
		pass(report, top, "The top-level directory is named after the component.")
	default:
		report.Mark("WARN", top, "The top-level directory SHOULD match the component name "+name+".")
	}

	// REG-046: subdirectories are allowed.
	composeRow(report, "MARGO-APP-REG-046", "Subdirectories", name, "Any number of subdirectories is allowed")

	var subdirs []string

	for d := range a.dirs {

		if top != "" && path.Dir(d) == top {
			subdirs = append(subdirs, strings.TrimPrefix(d, top+"/")+"/")
		}
	}

	sort.Strings(subdirs)

	if len(subdirs) > 0 {
		report.Mark("INFO", strings.Join(subdirs, ", "), "The top-level directory has subdirectories, which are allowed.")
	} else {
		report.Mark("INFO", "none", "The top-level directory has no subdirectories.")
	}
}

// composeReference is a file path that compose.yaml refers to.
type composeReference struct {
	where    string // e.g. services.web.env_file
	path     string
	optional bool // env_file with required: false
}

// validateComposeFile parses compose.yaml and checks it against the Compose
// Specification (REG-028) and the archive rules for referenced files
// (REG-026, 030, 031, 032).
func validateComposeFile(
	a *composeArchive,
	name string,
	report *ValidationReport,
) {

	tops := a.topLevel()

	top := ""

	if len(tops) == 1 {
		top = tops[0]
	}

	content, ok := a.files[top+"/compose.yaml"]

	if top == "" || !ok {

		notRunComposeRows(report, []string{
			"MARGO-APP-REG-026", "MARGO-APP-REG-028", "MARGO-APP-REG-030", "MARGO-APP-REG-031", "MARGO-APP-REG-032",
		}, "compose.yaml content", name, "the archive has no <top>/compose.yaml")

		return
	}

	var doc map[string]any

	yamlErr := yaml.Unmarshal(content, &doc)

	// REG-028: conforms to the Compose Specification.
	composeRow(report, "MARGO-APP-REG-028", "Compose Specification", name, "compose.yaml validates against "+composeSpecVersion)

	if yamlErr != nil {

		fail(report, "not YAML", "compose.yaml is not valid YAML: "+yamlErr.Error())

		notRunComposeRows(report, []string{
			"MARGO-APP-REG-026", "MARGO-APP-REG-030", "MARGO-APP-REG-031", "MARGO-APP-REG-032",
		}, "compose.yaml references", name, "compose.yaml is not valid YAML")

		return
	}

	if err := validateComposeSchema(doc); err != nil {
		fail(report, err.Error(), "The compose.yaml file MUST conform to the currently published Compose Specification.")
	} else {
		pass(report, composeSpecVersion, "compose.yaml conforms to the Compose Specification.")
	}

	envFiles, configs, includes, secrets := composeReferences(doc)

	// REG-026: every referenced file resolves within the top-level directory.
	composeRow(report, "MARGO-APP-REG-026", "Referenced files inside the top-level directory", name,
		"env_file, configs, include and extends paths resolve inside "+top+"/")

	refs := append(append(append([]composeReference{}, envFiles...), configs...), includes...)

	var outside, unresolved []string

	for _, r := range refs {

		p, ok := resolveComposePath(top, r.path)

		switch {
		case strings.Contains(r.path, "$"):
			unresolved = append(unresolved, r.where+": "+r.path)
		case !ok || !within(p, top):
			outside = append(outside, r.where+": "+r.path)
		}
	}

	switch {

	case len(outside) > 0:
		fail(report, strings.Join(outside, "; "), "Every file referenced in a Compose Archive MUST resolve within the top-level directory.")

	case len(refs) == 0:
		report.Mark("N/A", "-", "compose.yaml refers to no files.")

	case len(unresolved) > 0:
		pass(report, fmt.Sprintf("%d reference(s)", len(refs)), "Every literal file reference resolves within the top-level directory. Not resolved (interpolated): "+strings.Join(unresolved, "; ")+".")

	default:
		pass(report, fmt.Sprintf("%d reference(s)", len(refs)), "Every file reference resolves within the top-level directory.")
	}

	// REG-030: env_file and file-source configs are in the archive, by relative path.
	composeRow(report, "MARGO-APP-REG-030", "env_file and configs files included", name,
		"Each env_file and configs file is a relative path to a file in the archive")

	var notIncluded []string

	checked := 0

	for _, r := range append(append([]composeReference{}, envFiles...), configs...) {

		if strings.Contains(r.path, "$") {
			continue
		}

		checked++

		if path.IsAbs(r.path) || windowsAbsolute.MatchString(r.path) {
			notIncluded = append(notIncluded, r.where+": "+r.path+" (absolute)")
			continue
		}

		p, ok := resolveComposePath(top, r.path)

		if _, found := a.files[p]; ok && found {
			continue
		}

		if r.optional {
			continue
		}

		notIncluded = append(notIncluded, r.where+": "+r.path+" (not in the archive)")
	}

	switch {
	case len(notIncluded) > 0:
		fail(report, strings.Join(notIncluded, "; "), "Files referenced by compose.yaml env_file entries and file-source configs MUST be included in the archive and referenced by relative paths that resolve within the top-level directory.")
	case checked == 0:
		report.Mark("N/A", "-", "compose.yaml has no env_file entries or file-source configs.")
	default:
		pass(report, fmt.Sprintf("%d file(s)", checked), "Every env_file and configs file is included and referenced by a relative path.")
	}

	// REG-031: bind-mount source paths are not in the archive.
	composeRow(report, "MARGO-APP-REG-031", "Bind-mount paths not included", name, "No bind-mount source path is part of the archive")

	binds := composeBindMounts(doc)

	var included []string

	for _, b := range binds {

		if !strings.HasPrefix(b.path, ".") {
			continue
		}

		p, ok := resolveComposePath(top, b.path)

		if ok && a.contains(p) {
			included = append(included, b.where+": "+b.path)
		}
	}

	switch {
	case len(included) > 0:
		fail(report, strings.Join(included, "; "), "Bind-mount volume paths declared in compose.yaml volumes are runtime paths and MUST NOT be included in the Compose Archive.")
	case len(binds) == 0:
		report.Mark("N/A", "-", "compose.yaml declares no bind mounts.")
	default:
		pass(report, fmt.Sprintf("%d bind mount(s)", len(binds)), "No bind-mount source path is part of the archive.")
	}

	// REG-032: files of file-source secrets are not in the archive.
	composeRow(report, "MARGO-APP-REG-032", "Secret files not included", name, "No file of a file-source secret is part of the archive")

	var secretFiles []string

	for _, s := range secrets {

		if p, ok := resolveComposePath(top, s.path); ok && a.contains(p) {
			secretFiles = append(secretFiles, s.where+": "+s.path)
		}
	}

	switch {
	case len(secretFiles) > 0:
		fail(report, strings.Join(secretFiles, "; "), "Files for file-source secrets MUST NOT be included in the Compose Archive; secret provisioning is the responsibility of the device or WFM.")
	case len(secrets) == 0:
		report.Mark("N/A", "-", "compose.yaml declares no file-source secrets.")
	default:
		pass(report, fmt.Sprintf("%d secret(s)", len(secrets)), "No secret file is part of the archive.")
	}
}

// contains reports whether p is a file or directory of the archive.
func (a *composeArchive) contains(
	p string,
) bool {

	if _, ok := a.files[p]; ok {
		return true
	}

	return a.dirs[p]
}

// resolveComposePath resolves a path of compose.yaml against the top-level
// directory. ok is false for an absolute path.
func resolveComposePath(
	top string,
	p string,
) (string, bool) {

	if path.IsAbs(p) || windowsAbsolute.MatchString(p) {
		return p, false
	}

	return path.Clean(path.Join(top, p)), true
}

// composeReferences collects the file paths compose.yaml refers to.
func composeReferences(
	doc map[string]any,
) (envFiles, configs, includes, secrets []composeReference) {

	services, _ := doc["services"].(map[string]any)

	for _, svcName := range sortedKeys(services) {

		svc, _ := services[svcName].(map[string]any)

		switch v := svc["env_file"].(type) {

		case string:
			envFiles = append(envFiles, composeReference{where: "services." + svcName + ".env_file", path: v})

		case []any:

			for _, item := range v {

				switch e := item.(type) {

				case string:
					envFiles = append(envFiles, composeReference{where: "services." + svcName + ".env_file", path: e})

				case map[string]any:

					p, _ := e["path"].(string)
					required, set := e["required"].(bool)

					envFiles = append(envFiles, composeReference{where: "services." + svcName + ".env_file", path: p, optional: set && !required})
				}
			}
		}

		if ext, ok := svc["extends"].(map[string]any); ok {

			if f, ok := ext["file"].(string); ok {
				includes = append(includes, composeReference{where: "services." + svcName + ".extends.file", path: f})
			}
		}
	}

	topConfigs, _ := doc["configs"].(map[string]any)

	for _, cfgName := range sortedKeys(topConfigs) {

		cfg, _ := topConfigs[cfgName].(map[string]any)

		if f, ok := cfg["file"].(string); ok {
			configs = append(configs, composeReference{where: "configs." + cfgName + ".file", path: f})
		}
	}

	addInclude := func(p any) {

		switch v := p.(type) {

		case string:
			includes = append(includes, composeReference{where: "include", path: v})

		case []any:

			for _, s := range v {

				if str, ok := s.(string); ok {
					includes = append(includes, composeReference{where: "include", path: str})
				}
			}
		}
	}

	switch v := doc["include"].(type) {

	case string:
		addInclude(v)

	case []any:

		for _, item := range v {

			if m, ok := item.(map[string]any); ok {
				addInclude(m["path"])
			} else {
				addInclude(item)
			}
		}
	}

	topSecrets, _ := doc["secrets"].(map[string]any)

	for _, secName := range sortedKeys(topSecrets) {

		sec, _ := topSecrets[secName].(map[string]any)

		if f, ok := sec["file"].(string); ok {
			secrets = append(secrets, composeReference{where: "secrets." + secName + ".file", path: f})
		}
	}

	return envFiles, configs, includes, secrets
}

// composeBindMounts returns the source paths of the bind mounts of every
// service: short syntax SRC:DST[:MODE] with a path source, or long syntax
// with type: bind.
func composeBindMounts(
	doc map[string]any,
) []composeReference {

	var out []composeReference

	services, _ := doc["services"].(map[string]any)

	for _, svcName := range sortedKeys(services) {

		svc, _ := services[svcName].(map[string]any)
		volumes, _ := svc["volumes"].([]any)

		where := "services." + svcName + ".volumes"

		for _, v := range volumes {

			switch vol := v.(type) {

			case string:

				src := strings.SplitN(vol, ":", 2)[0]

				if strings.Contains(vol, ":") && (strings.HasPrefix(src, ".") || strings.HasPrefix(src, "/") || strings.HasPrefix(src, "~")) {
					out = append(out, composeReference{where: where, path: src})
				}

			case map[string]any:

				if t, _ := vol["type"].(string); t == "bind" {

					if src, ok := vol["source"].(string); ok {
						out = append(out, composeReference{where: where, path: src})
					}
				}
			}
		}
	}

	return out
}

var composeSchema *jsonschema.Schema

// validateComposeSchema validates a parsed compose.yaml against the pinned
// Compose Specification schema.
func validateComposeSchema(
	doc map[string]any,
) error {

	if composeSchema == nil {

		compiler := jsonschema.NewCompiler()

		if err := compiler.AddResource("compose_spec.json", bytes.NewReader(composeSpecSchema)); err != nil {
			return fmt.Errorf("schema: %v", err)
		}

		s, err := compiler.Compile("compose_spec.json")

		if err != nil {
			return fmt.Errorf("schema: %v", err)
		}

		composeSchema = s
	}

	data, err := json.Marshal(doc)

	if err != nil {
		return fmt.Errorf("compose.yaml cannot be read as JSON: %v", err)
	}

	var value any

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()

	if err := dec.Decode(&value); err != nil {
		return err
	}

	if err := composeSchema.Validate(value); err != nil {

		var ve *jsonschema.ValidationError

		if errors.As(err, &ve) {
			return errors.New(leafErrors(ve))
		}

		return err
	}

	return nil
}

// leafErrors returns the most specific schema errors, one line each.
func leafErrors(
	ve *jsonschema.ValidationError,
) string {

	var out []string

	var walk func(e *jsonschema.ValidationError)

	walk = func(e *jsonschema.ValidationError) {

		if len(e.Causes) == 0 {

			loc := e.InstanceLocation

			if loc == "" {
				loc = "/"
			}

			out = append(out, loc+": "+e.Message)

			return
		}

		for _, c := range e.Causes {
			walk(c)
		}
	}

	walk(ve)

	out = dedupe(out)

	if len(out) > 5 {
		out = append(out[:5], fmt.Sprintf("and %d more", len(out)-5))
	}

	return strings.Join(out, "; ")
}

// dedupe returns items without repeats, keeping the first occurrence.
func dedupe(items []string) []string {
	seen := map[string]bool{}

	var out []string

	for _, s := range items {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}

	return out
}

// sortedKeys returns the keys of m in sorted order.
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))

	for k := range m {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	return keys
}

// notRunComposeRows adds one NOT RUN row per requirement ID for a component.
func notRunComposeRows(
	report *ValidationReport,
	ids []string,
	field string,
	component string,
	reason string,
) {

	report.MarkEach(ids, fmt.Sprintf("%s (%s)", field, component), "compose", "-", "NOT RUN", "-", "Not run because "+reason+".")
}

// failComposeRow turns the last row of requirement crID for a component into
// a FAIL, when a later step shows that its earlier PASS does not hold.
func failComposeRow(
	report *ValidationReport,
	crID string,
	component string,
	actual string,
	remarks string,
) {

	suffix := " (" + component + ")"

	for i := len(report.Entries) - 1; i >= 0; i-- {

		e := &report.Entries[i]

		if e.CRID == crID && strings.HasSuffix(e.Field, suffix) {
			e.Status = "FAIL"
			e.ActualValue = actual
			e.Remarks = remarks
			report.Status = "FAILED"

			return
		}
	}
}
