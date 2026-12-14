# Compose component registry checks

The Application Supplier runner checks Compose components after the existing OCI
reachability check. This closes the false positive described in
https://github.com/margo/conformance_test_toolkit/issues/18 .

The check fetches the referenced component manifest, verifies its digest/size,
and reports the Margo artifact type, single layer media type, required layer
annotations, revision match and optional OCI version annotation. It retrieves
the layer by digest and checks its digest/size before reading the gzip/tar stream.
The archive must have exactly one top-level directory with a regular
`compose.yaml`. Absolute paths and `..` path segments are rejected. No content
is extracted or executed; the directory name need not match the component name.

CR-ID mapping follows `MARGO-APP-REG-021`–`025`, `027`, `029`, `035`, `036`, `037`,
`038` and `039` in the PR3 requirements document at
https://github.com/margo/conformance_documentation/blob/4d67ca2f60f513f75d9f3838d67a976f40acc826/docs/persona_based_content/app_supplier_conf_requirements.md .
That requirements revision is on the PR3 documentation branch, not its current
main branch. Normative source:
https://docs.margo.org/specification/applications/application-registry#compose-component-registry .

Limits: manifest 1 MiB, compressed layer 32 MiB, expanded stream 256 MiB,
10,000 tar entries and a 30-second network context. Exceeding a size/entry limit
or a registry timeout is `NOT RUN`, not a package conformance failure.
This initial change does not validate Compose semantics, referenced env/config
files, excluded bind mounts/secrets, link-target safety, signing or deployment.
A structural pass is not a complete compliance claim.

Run from `ctt-runner/app-supplier/scripts`:

```sh
go test -race ./...
go vet ./...
```

Tests include a local HTTP registry boundary and unchanged public components
from `industrial-aiops/iaiops-compose`: 0.33.0 must fail (Docker Compose publish
format), while 0.34.0 passes the checks above. Their exact manifest/layer bytes,
digests, origin and license are retained under `testdata/compose-registry`.
No external registry or device is required to run the tests.

## Review follow-up — 2026-12-12

Each checked requirement has its own result. Archive digest/gzip/tar integrity
has a separate diagnostic row without a requirement ID; unverified content does
not generate speculative per-rule failures. Global PAX headers from `git archive`
are metadata, not directory entries (and still count toward resource limits).
REG-037 explicitly rejects observed Docker Compose publish formats; it does not
attest which command originally produced an otherwise valid artifact. Component
names are included in all result titles. Optional REG-040 remains outside this
focused follow-up.

Added regressions use an actual temporary Git repository/archive, independent
annotation/archive rule failures, explicit REG-037 results, and local registry
timeouts both before response headers and during body reads for manifests/blobs.
The unchanged digest-pinned 0.33.0 rejection and 0.34.0 acceptance remain covered.
No live WFM/device or complete conformance run is claimed.

Local validation: Go 1.26.4 on macOS/arm64, `go test -race -count=5 ./...`
and `go vet ./...` passed from `ctt-runner/app-supplier/scripts`. A separate
JSON test run recorded 76 passing tests/subtests. These are local test results,
not upstream CI or device acceptance.

## Archive reporting follow-up — 2026-12-14

REG-022 now carries the archive result after a valid layer media type, replacing
its provisional manifest PASS. It therefore appears once, rather than as both
PASS and FAIL, when verified content cannot be read as tar+gzip. Such content
fails REG-022; REG-025/027/029/035/036 are explicitly NOT RUN. A registry timeout
or validation resource limit remains NOT RUN, not evidence of a format violation.
New local-registry regressions use digest-valid non-gzip data, gzip containing
invalid tar data, and a damaged gzip checksum. Nothing is extracted or executed.

Maintainer independently reported successful race/vet and released 0.33.0
rejection / 0.34.0 acceptance in the PR review. That is maintainer evidence,
not a new live-registry/device run by this follow-up.

Follow-up validation on Linux/amd64, Go 1.25.10: `go test -race -count=5 ./...`
and `go vet ./...` passed. JSON replay recorded 80 passing tests/subtests and
zero failures. Tests used local HTTP registry fixtures; no upstream CI or new
live package/device acceptance is claimed.
