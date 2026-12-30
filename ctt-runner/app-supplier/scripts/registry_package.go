package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/registry/remote"
)

// validateManifestPushed judges what a Pushing Manifests PUT leaves in the
// registry (MARGO-APP-REG-002): the manifest is addressable by its tag and by
// its digest with the same bytes, and the registry serves it with the
// Content-Type of its mediaType. The push itself cannot be observed later.
func validateManifestPushed(
	repo *remote.Repository,
	body []byte,
	manifest *Manifest,
	report *ValidationReport,
) {

	report.Check(
		"MARGO-APP-REG-002",
		"Application Package Manifest (pushed per Pushing Manifests)",
		"registry",
		"Addressable by tag and by digest with the same bytes; served with Content-Type "+orMissing(manifest.MediaType),
	)

	dgst := sha256Digest(body)

	desc, rc, err := repo.FetchReference(context.Background(), dgst)

	if err != nil {

		report.Fail(
			dgst,
			fmt.Sprintf("The manifest is not retrievable by its digest: %v", err),
		)

		return
	}

	defer rc.Close()

	byDigest, err := io.ReadAll(rc)

	switch {

	case err != nil:

		report.Fail(dgst, fmt.Sprintf("The manifest could not be read by its digest: %v", err))

	case !bytes.Equal(byDigest, body):

		report.Fail(dgst, "The manifest retrieved by digest differs from the one retrieved by tag.")

	case desc.MediaType != manifest.MediaType:

		report.Fail(
			orMissing(desc.MediaType),
			fmt.Sprintf("The registry serves the manifest with Content-Type %q, but its mediaType is %q. A manifest MUST be pushed with a Content-Type that matches its mediaType.", desc.MediaType, manifest.MediaType),
		)

	default:

		report.Pass(
			dgst,
			"The manifest is addressable by tag and by digest, and the registry serves it with its mediaType.",
		)
	}
}

// tagList is the response of GET /v2/<name>/tags/list.
type tagList struct {
	Name *string   `json:"name"`
	Tags *[]string `json:"tags"`
}

// validateTagListFormat checks the raw tag-list response of the Application
// Package repository (MARGO-APP-REG-004). This rule binds the registry service
// the application supplier publishes to.
func validateTagListFormat(
	repo *remote.Repository,
	report *ValidationReport,
) {

	name := repo.Reference.Repository

	report.Check(
		"MARGO-APP-REG-004",
		"Tag list format",
		"registry",
		`GET /v2/`+name+`/tags/list returns {"name": "`+name+`", "tags": [...]}`,
	)

	scheme := "https"

	if repo.PlainHTTP {
		scheme = "http"
	}

	url := fmt.Sprintf("%s://%s/v2/%s/tags/list", scheme, repo.Reference.Registry, name)

	req, err := http.NewRequest(http.MethodGet, url, nil)

	if err != nil {
		report.Fail("-", err.Error())
		return
	}

	resp, err := repo.Client.Do(req)

	if err != nil {
		report.Fail("-", fmt.Sprintf("GET %s failed: %v", url, err))
		return
	}

	defer resp.Body.Close()

	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))

	if resp.StatusCode != http.StatusOK {

		report.Fail(
			fmt.Sprintf("HTTP %d", resp.StatusCode),
			fmt.Sprintf("The registry %s did not list the tags of %s.", repo.Reference.Registry, name),
		)

		return
	}

	var list tagList

	if err := json.Unmarshal(data, &list); err != nil {

		report.Fail("not JSON", fmt.Sprintf("The tag list of the registry %s is not JSON: %v", repo.Reference.Registry, err))

		return
	}

	var problems []string

	switch {
	case list.Name == nil:
		problems = append(problems, `"name" is missing`)
	case *list.Name != name:
		problems = append(problems, fmt.Sprintf(`"name" is %q, not %q`, *list.Name, name))
	}

	if list.Tags == nil {
		problems = append(problems, `"tags" is missing`)
	}

	if len(problems) > 0 {

		report.Fail(
			strings.Join(problems, "; "),
			fmt.Sprintf("The tag list of the registry %s MUST conform to the OCI Distribution Listing Tags format (name, tags).", repo.Reference.Registry),
		)

		return
	}

	report.Pass(
		fmt.Sprintf("name %s, %d tag(s)", *list.Name, len(*list.Tags)),
		"The tag list conforms to the OCI Distribution Listing Tags format.",
	)
}

// validatePackagePointers checks that the manifest points to every part of the
// Application Package and that each pointer resolves in the registry
// (MARGO-APP-REG-007): the Application Description layer, a layer for every
// resource file of metadata.catalog.application, and a blob for every layer.
func validatePackagePointers(
	repo *remote.Repository,
	manifest *Manifest,
	raw map[string]any,
	report *ValidationReport,
) {

	report.Check(
		"MARGO-APP-REG-007",
		"Application Package Manifest (pointers to all parts)",
		"manifest",
		"A layer for the Application Description and for every resource file; every layer's blob is in the registry",
	)

	var missing []string

	descriptions := 0

	for _, l := range manifest.Layers {
		if l.MediaType == mediaTypeDescription {
			descriptions++
		}
	}

	if descriptions == 0 {
		missing = append(missing, "no layer for the Application Description")
	}

	resources := catalogResources(raw)

	kinds := make([]string, 0, len(resources))

	for kind := range resources {
		kinds = append(kinds, kind)
	}

	sort.Strings(kinds)

	for _, kind := range kinds {

		file := resources[kind]
		found := false

		for _, l := range manifest.Layers {

			if layerTitle(l) == file {
				found = true
				break
			}
		}

		if !found {
			missing = append(missing, fmt.Sprintf("no layer for %s %s", kind, file))
		}
	}

	for _, l := range manifest.Layers {

		dgst, err := digest.Parse(l.Digest)

		if err != nil {
			missing = append(missing, fmt.Sprintf("%s: invalid digest %q", layerTitle(l), l.Digest))
			continue
		}

		exists, err := repo.Blobs().Exists(
			context.Background(),
			ocispec.Descriptor{MediaType: l.MediaType, Digest: dgst, Size: l.Size},
		)

		if err != nil || !exists {
			missing = append(missing, fmt.Sprintf("%s: blob %s not in the registry", layerTitle(l), l.Digest))
		}
	}

	if len(missing) > 0 {

		report.Fail(
			strings.Join(missing, "; "),
			"The Application Package Manifest MUST contain pointers to all parts of the Application Package in the Application Registry.",
		)

		return
	}

	report.Pass(
		fmt.Sprintf("%d layer(s), %d resource(s)", len(manifest.Layers), len(resources)),
		"The manifest points to every part of the Application Package, and every part is in the registry.",
	)
}

// validateManifestPerVersion checks that no two versions share one manifest
// (MARGO-APP-REG-008): two tags of the repository that resolve to the same
// digest are two versions with one manifest.
func validateManifestPerVersion(
	repo *remote.Repository,
	report *ValidationReport,
) {

	report.Check(
		"MARGO-APP-REG-008",
		"One manifest per version",
		"registry",
		"Each tag (version) of the repository resolves to its own manifest",
	)

	tags, err := listTags(repo)

	if err != nil {
		report.Fail("tags not listed", fmt.Sprintf("The tags could not be listed: %v", err))
		return
	}

	byDigest := map[string][]string{}

	for _, tag := range tags {

		dgst, err := resolveDigest(repo, tag)

		if err != nil {
			continue
		}

		byDigest[dgst] = append(byDigest[dgst], tag)
	}

	var shared []string

	for dgst, group := range byDigest {

		if len(group) > 1 {

			sort.Strings(group)
			shared = append(shared, fmt.Sprintf("%s share %s", strings.Join(group, ", "), dgst))
		}
	}

	sort.Strings(shared)

	switch {

	case len(shared) > 0:

		report.Fail(
			strings.Join(shared, "; "),
			"Each version of an Application Package MUST have its own OCI image manifest.",
		)

	case len(tags) == 1:

		report.Pass(
			tags[0],
			"One version is present in the repository; it has its own manifest.",
		)

	default:

		report.Pass(
			fmt.Sprintf("%d versions", len(tags)),
			"Every version of the Application Package has its own manifest.",
		)
	}
}

// MarkEach adds one row per requirement ID, all with the same status, so that
// every row carries exactly one requirement ID (for example a group of checks
// that is NOT RUN for one reason).
func (r *ValidationReport) MarkEach(
	ids []string,
	field string,
	dataType string,
	expected string,
	status string,
	actual string,
	details string,
) {

	for _, id := range ids {
		r.Check(id, field, dataType, expected)
		r.Mark(status, actual, details)
	}
}

// RepeatLast adds a copy of the last row under another requirement ID. Use it
// only when the requirement catalogue states the same requirement under two
// IDs, so that each ID still has its own row.
func (r *ValidationReport) RepeatLast(
	crId string,
) {

	if len(r.Entries) == 0 {
		return
	}

	entry := r.Entries[len(r.Entries)-1]
	entry.CRID = crId

	r.Entries = append(r.Entries, entry)
}
