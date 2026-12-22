package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
	htmsighttp "github.com/lestrrat-go/htmsig/http"
)

const (
	WFMPort          = ":3001"
	OTLPPort         = ":4318" // OTLP HTTP receiver (plain HTTP, insecure — matches sandbox device OTEL config)
	PromWritePort    = ":9090" // Prometheus Remote Write receiver
	ClientsFile      = "./data/clients.json"
	DeploymentsFile  = "./data/deployments.json"
)

// Global state
var (
	clients          = make(map[string]ClientData)
	deployments      = make(map[string]DeploymentData)
	mu               sync.RWMutex
	assertionsConfig *AssertionsConfig

	// Observability telemetry counters — incremented by the OTLP/Prometheus receivers.
	telemetryMu      sync.RWMutex
	otlpTracesCount  int64
	otlpMetricsCount int64
	otlpLogsCount    int64
	promWriteCount   int64
)

// Assertions loaded from JSON (data-driven validation)
type AssertionsConfig struct {
	Endpoints            map[string]EndpointAssertion `json:"endpoints"`
	ErrorResponses       map[string]ErrorResponseSpec `json:"error_responses"`
	RejectedCertificates []string                     `json:"rejected_certificates,omitempty"`
	// DeviceExpectations are rules a real device's requests are judged against
	// without the request being rejected: what a Margo device must declare or
	// send beyond what the API schema requires. Keyed like Endpoints; the result
	// of every rule is recorded with the request (see journal.go).
	DeviceExpectations map[string][]ValidationRule `json:"device_expectations,omitempty"`
}

type EndpointAssertion struct {
	Path               string                 `json:"path"`
	Method             string                 `json:"method"`
	StatusCode         int                    `json:"status_code"`
	ValidationErrorKey string                 `json:"validation_error_key,omitempty"`
	Validations        []ValidationRule       `json:"validations"`
	ResponseStructure  map[string]interface{} `json:"response_structure"`
}

type ValidationRule struct {
	RuleID      string      `json:"rule_id"`
	Field       string      `json:"field"`
	Type        string      `json:"type"`
	Required    bool        `json:"required"`
	RequiredIf  string      `json:"requiredIf,omitempty"`
	Value       interface{} `json:"value,omitempty"`
	Enum        []string    `json:"enum,omitempty"`
	MinLength   int         `json:"minLength,omitempty"`
	// Pattern: for "string" — a regular expression the value must match.
	Pattern string `json:"pattern,omitempty"`
	MinItems    int         `json:"minItems,omitempty"`
	ItemsType   string      `json:"itemsType,omitempty"`
	ItemsEnum   []string    `json:"itemsEnum,omitempty"`
	// ItemsInclude: for "array" — every listed value must be among the items.
	ItemsInclude []string `json:"itemsInclude,omitempty"`
	// ValuesOneOf: for "object" — every value must be one of these kinds:
	// "string", "number", "boolean", "string[]", "number[]".
	ValuesOneOf []string `json:"valuesOneOf,omitempty"`
	// KeyPrefix: the rule applies to each key of the object at Field that starts
	// with this prefix: Pattern judges the key, Type judges its value.
	KeyPrefix string `json:"keyPrefix,omitempty"`
	// AppliesIf (device_expectations only): the rule is judged only when the
	// body meets this condition; otherwise it records no verdict.
	AppliesIf *ValidationRule `json:"appliesIf,omitempty"`
	// MatchesServed (device_expectations only): the values at Field must be
	// exactly what the mock WFM served for the reported deployment:
	// "metadataName" or "componentNames" (see servedDeploymentFacts).
	MatchesServed string `json:"matchesServed,omitempty"`
	// AtLeastServed (device_expectations only): the number at Field must be at
	// least the served fact of this name (see probeServedFacts), e.g.
	// "capacity.memoryBytes". No verdict when the fact is not known.
	AtLeastServed string `json:"atLeastServed,omitempty"`
	// AtMostServed: the same, but the number at Field must be at most the fact.
	AtMostServed string `json:"atMostServed,omitempty"`
	// InServed (device_expectations only): the value at Field must be one of
	// the served fact's values, e.g. "manifestVersionsHolding".
	InServed string `json:"inServed,omitempty"`
	// InServedFloor: a fact holding the lowest value known; a value below it
	// predates what the mock WFM saw (e.g. before its restart): no verdict.
	InServedFloor string `json:"inServedFloor,omitempty"`
	// ItemsEqual (device_expectations only): for each item of the array at
	// Field that has the ItemsWhere sub-field, the two sub-fields of
	// ItemsEqual must be equal, unless a sub-field in ItemsUnless has one of
	// the listed values. No verdict when no item applies.
	// RootOnlyKeys (device_expectations only): keys matching this pattern may
	// appear only at the root of the body (e.g. "^x-" for specification
	// extensions, MGMT-036). No verdict when no matching key appears at all.
	RootOnlyKeys string `json:"rootOnlyKeys,omitempty"`
	ItemsEqual  []string            `json:"itemsEqual,omitempty"`
	ItemsWhere  string              `json:"itemsWhere,omitempty"`
	ItemsUnless map[string][]string `json:"itemsUnless,omitempty"`
	// MostSevereOf (device_expectations only): the value at Field must be the
	// most severe of the values at this path, by the order in Precedence (most
	// severe first). No verdict when none of those values is in Precedence.
	MostSevereOf string   `json:"mostSevereOf,omitempty"`
	Precedence   []string `json:"precedence,omitempty"`
	Description   string `json:"description"`
}

type ErrorResponseSpec struct {
	StatusCode int    `json:"status_code"`
	Format     string `json:"format"`
	Status     string `json:"status,omitempty"`
}

// Data structures per Margo spec
type ClientData struct {
	ID              string                 `json:"id"`
	Certificate     string                 `json:"certificate"`
	OnboardedAt     time.Time              `json:"onboarded_at"`
	Capabilities    map[string]interface{} `json:"capabilities,omitempty"`
	DeploymentsData []string               `json:"deployments,omitempty"`
	ManifestVersion int                    `json:"manifest_version,omitempty"`
	// DeviceID is the device this client's deployments are assigned to
	// (ApplicationDeployment metadata.deviceId). MIAF clients only.
	DeviceID string `json:"device_id,omitempty"`
	// NegativeFixture, when set, makes GET /deployments serve a deliberately
	// spec-violating manifest for this client (see negative_fixtures.go). It is
	// set only via the test-control endpoint; "" means serve a conformant
	// manifest.
	NegativeFixture NegativeFixture `json:"negative_fixture,omitempty"`
}

type DeploymentData struct {
	ID            string        `json:"id"`
	ClientID      string        `json:"client_id"`
	StatusHistory []interface{} `json:"status_history"`
}

type ValidationError struct {
	RuleID string `json:"rule_id"`
	Error  string `json:"error"`
	Field  string `json:"field,omitempty"` // request body field the rule checks
}

type ResponseError struct {
	Status    string            `json:"status,omitempty"`
	Errors    []ValidationError `json:"errors,omitempty"`
	Error     string            `json:"error,omitempty"`
	Message   string            `json:"message,omitempty"`
	ClientID  string            `json:"clientId,omitempty"`
	Timestamp string            `json:"timestamp,omitempty"`
}

// ===== VALIDATION ENGINE (Reads from assertions.json) =====

func loadAssertions(filePath string) (*AssertionsConfig, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read assertions file: %w", err)
	}

	var config AssertionsConfig
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("failed to parse assertions JSON: %w", err)
	}

	log.Printf("✓ Loaded assertions from: %s", filePath)
	return &config, nil
}

// validateRequest applies rules from assertions.json to incoming request
func validateRequest(endpointKey string, body map[string]interface{}) []ValidationError {
	endpoint, exists := assertionsConfig.Endpoints[endpointKey]
	if !exists {
		log.Printf("⚠ No assertions found for endpoint: %s", endpointKey)
		return []ValidationError{}
	}

	var errors []ValidationError

	// Apply each validation rule from assertions
	for _, rule := range endpoint.Validations {
		if err := applyRule(rule, body); err != nil {
			err.Field = rule.Field
			errors = append(errors, *err)
		}
	}

	return errors
}

// applyRule checks ONE data-driven rule (loaded from manifests/assertions.json,
// via the ValidationRule struct) against one parsed request body, and returns
// either nil (the body satisfies this rule) or a *ValidationError describing
// what's wrong. It's called once per rule, for every rule an endpoint has, by
// validateRequest() — so the mock WFM's entire request-validation behavior
// for capabilities/status/etc. is just "loop over the endpoint's rules,
// collect whichever applyRule() calls return non-nil". This is what lets the
// assertions.json file change validation behavior (add a required field,
// tighten an enum, ...) without touching any Go code at all.
//
// The logic has three stages, each an early-return:
//  1. RequiredIf: if this rule only applies when some OTHER field is present
//     (e.g. "cpus[].cores is required, but only if cpus[] exists at all"),
//     and that field is missing, this rule doesn't apply — pass silently.
//  2. Required: if the rule's own field is missing and the rule says it must
//     be present, that's the failure. If the field is simply missing and
//     wasn't required, there's nothing further to check — pass.
//  3. Type/shape checking: if the field IS present, walk every value found at
//     that path (there can be more than one if the field lives inside an
//     array — see getFieldValues) and check it against whichever of
//     Type/MinLength/Value/Enum/MinItems the rule specifies. Each Type case
//     (string/array/object/number/boolean) is a self-contained block; the
//     "array" case additionally calls validateArrayItem() for each element to
//     check ItemsType/ItemsEnum (e.g. "every entry in supportedRuntimes[]
//     must be a string"). A per-item nested field
//     requirement like "every cpus[] entry needs its own cores field" is NOT
//     handled here — that's a separate rule in assertions.json with a
//     wildcard path (e.g. "properties.cpus.*.cores"), resolved by
//     getFieldValues and checked by its own, independent applyRule() call.
// evaluateExpectations judges a request body against assertions.json's
// device_expectations for the endpoint: rule ID → "pass", or what is wrong.
func evaluateExpectations(endpointKey string, body map[string]interface{}, served map[string][]string) map[string]string {
	if assertionsConfig == nil {
		return nil
	}
	rules := assertionsConfig.DeviceExpectations[endpointKey]
	if len(rules) == 0 {
		return nil
	}
	out := make(map[string]string, len(rules))
	for _, rule := range rules {
		if rule.AppliesIf != nil && applyRule(*rule.AppliesIf, body) != nil {
			continue // the condition does not hold: nothing to judge
		}
		if rule.KeyPrefix != "" && len(prefixedKeys(body, rule)) == 0 {
			continue
		}
		if rule.InServed != "" {
			want, known := served[rule.InServed]
			if !known {
				continue
			}
			got, _ := getFieldValue(body, rule.Field)
			if floor, ok := served[rule.InServedFloor]; ok && len(floor) == 1 {
				f, _ := strconv.ParseFloat(floor[0], 64)
				if g, isNum := got.(float64); isNum && g < f {
					continue
				}
			}
			if containsString(want, fmt.Sprintf("%v", got)) {
				out[rule.RuleID] = "pass"
			} else {
				out[rule.RuleID] = fmt.Sprintf("%s (%s is %v; %s: %v)", rule.Description, rule.Field, got, rule.InServed, want)
			}
			continue
		}
		if rule.RootOnlyKeys != "" {
			if verdict := rootOnlyKeysVerdict(rule, body); verdict != "" {
				out[rule.RuleID] = verdict
			}
			continue
		}
		if rule.MostSevereOf != "" {
			if verdict := mostSevereVerdict(rule, body); verdict != "" {
				out[rule.RuleID] = verdict
			}
			continue
		}
		if len(rule.ItemsEqual) == 2 {
			if verdict := itemsEqualVerdict(rule, body); verdict != "" {
				out[rule.RuleID] = verdict
			}
			continue
		}
		if name, atMost := firstNonEmptyString(rule.AtLeastServed, rule.AtMostServed), rule.AtMostServed != ""; name != "" {
			want, known := served[name]
			if !known || len(want) == 0 {
				continue
			}
			bound, _ := strconv.ParseFloat(want[0], 64)
			got, _ := getFieldValue(body, rule.Field)
			f, isNum := got.(float64)
			switch {
			case got == nil:
				out[rule.RuleID] = fmt.Sprintf("%s (%s is not known yet, but %s already is)", rule.Description, rule.Field, name)
			case !isNum:
				out[rule.RuleID] = fmt.Sprintf("%s (%s must be a number, got %v)", rule.Description, rule.Field, got)
			case !atMost && f < bound, atMost && f > bound:
				relation := "less than"
				if atMost {
					relation = "more than"
				}
				out[rule.RuleID] = fmt.Sprintf("%s (%s is %s, %s %s = %s)", rule.Description, rule.Field,
					strconv.FormatFloat(f, 'f', -1, 64), relation, name, strconv.FormatFloat(bound, 'f', -1, 64))
			default:
				out[rule.RuleID] = "pass"
			}
			continue
		}
		if rule.MatchesServed != "" {
			want, known := served[rule.MatchesServed]
			if !known {
				continue // not a deployment this mock WFM served
			}
			if err := matchServed(rule, body, want); err != "" {
				out[rule.RuleID] = firstNonEmptyString(rule.Description, err) + " (" + err + ")"
			} else {
				out[rule.RuleID] = "pass"
			}
			continue
		}
		if err := applyRule(rule, body); err != nil {
			out[rule.RuleID] = firstNonEmptyString(rule.Description, err.Error) + " (" + err.Error + ")"
		} else {
			out[rule.RuleID] = "pass"
		}
	}
	return out
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// matchServed compares the string values at rule.Field, as a multiset, with
// the values the mock WFM served. It returns "" when they are the same.
func matchServed(rule ValidationRule, body map[string]interface{}, want []string) string {
	values, _ := getFieldValues(body, rule.Field)
	got := make([]string, 0, len(values))
	for _, v := range values {
		got = append(got, fmt.Sprintf("%v", v))
	}
	sortedGot := append([]string(nil), got...)
	sortedWant := append([]string(nil), want...)
	sort.Strings(sortedGot)
	sort.Strings(sortedWant)
	if strings.Join(sortedGot, "\x00") != strings.Join(sortedWant, "\x00") || len(sortedGot) != len(sortedWant) {
		return fmt.Sprintf("%s is %v; the deployment served by the WFM has %v", rule.Field, got, want)
	}
	return ""
}

var (
	servedMetadataName  = regexp.MustCompile(`(?m)^metadata:\s*\n(?:[ \t]+.*\n)*?[ \t]+name:[ \t]*(\S+)`)
	servedComponentName = regexp.MustCompile(`(?m)^[ \t]+- name:[ \t]*(\S+)`)
)

// servedDeploymentFacts reads metadata.name and the component names from the
// ApplicationDeployment YAML this mock WFM serves for deploymentID (its own
// templates, so a line scan is enough).
func servedDeploymentFacts(deploymentID string) map[string][]string {
	yaml := string(buildDeploymentYAML("", deploymentID, ""))
	m := servedMetadataName.FindStringSubmatch(yaml)
	if m == nil {
		return nil
	}
	facts := map[string][]string{"metadataName": {m[1]}, "componentNames": {}}
	if i := strings.Index(yaml, "components:"); i >= 0 {
		for _, c := range servedComponentName.FindAllStringSubmatch(yaml[i:], -1) {
			facts["componentNames"] = append(facts["componentNames"], c[1])
		}
	}
	return facts
}

// mostSevereVerdict: "pass" when the value at rule.Field is the most severe
// of the values at rule.MostSevereOf (MGMT-075: the overall status.state of a
// deployment against its components' states), what is wrong otherwise, or ""
// when no value at rule.MostSevereOf is in rule.Precedence.
func mostSevereVerdict(rule ValidationRule, body map[string]interface{}) string {
	values, _ := getFieldValues(body, rule.MostSevereOf)
	worst := -1
	for _, v := range values {
		for i, p := range rule.Precedence {
			if fmt.Sprintf("%v", v) == p && (worst < 0 || i < worst) {
				worst = i
			}
		}
	}
	if worst < 0 {
		return ""
	}
	got, _ := getFieldValue(body, rule.Field)
	if fmt.Sprintf("%v", got) == rule.Precedence[worst] {
		return "pass"
	}
	return fmt.Sprintf("%s is %v, but the most severe of %s is %s (precedence: %s)",
		rule.Field, got, rule.MostSevereOf, rule.Precedence[worst], strings.Join(rule.Precedence, " > "))
}

// itemsEqualVerdict: "pass", what differs, or "" when no item applies.
func itemsEqualVerdict(rule ValidationRule, body map[string]interface{}) string {
	list, _ := getFieldValue(body, rule.Field)
	items, _ := list.([]interface{})
	applied := 0
	var wrong []string
	for _, it := range items {
		item, ok := it.(map[string]interface{})
		if !ok {
			continue
		}
		if _, has := getFieldValue(item, rule.ItemsWhere); rule.ItemsWhere != "" && !has {
			continue
		}
		skip := false
		for path, values := range rule.ItemsUnless {
			if v, has := getFieldValue(item, path); has && containsString(values, fmt.Sprintf("%v", v)) {
				skip = true
			}
		}
		if skip {
			continue
		}
		applied++
		left, _ := getFieldValue(item, rule.ItemsEqual[0])
		right, _ := getFieldValue(item, rule.ItemsEqual[1])
		if left == nil || fmt.Sprintf("%v", left) != fmt.Sprintf("%v", right) {
			wrong = append(wrong, fmt.Sprintf("%s %v, %s %v", rule.ItemsEqual[1], right, rule.ItemsEqual[0], left))
		}
	}
	switch {
	case applied == 0:
		return ""
	case len(wrong) == 0:
		return "pass"
	default:
		return fmt.Sprintf("%s (%s)", rule.Description, strings.Join(wrong, "; "))
	}
}

// servedCapacity matches the capacityRequirements values of a served deployment.
var servedCapacity = regexp.MustCompile(`(?m)^\s+(memory|storage|cores):\s*"?([0-9.]+)(Ki|Mi|Gi|Ti|Pi|Ei)?"?\s*$`)

var binaryUnits = map[string]float64{"": 1, "Ki": 1 << 10, "Mi": 1 << 20, "Gi": 1 << 30, "Ti": 1 << 40, "Pi": 1 << 50, "Ei": 1 << 60}

// probeServedFacts are the facts a probe report is judged against: the
// capacityRequirements of the deployment it runs under (capacity.memoryBytes,
// capacity.storageBytes, capacity.cores) and the largest properties.cpus[].cores
// its device reported (reported.cores).
func probeServedFacts(deploymentID, owner string) map[string][]string {
	facts := servedDeploymentFacts(deploymentID)
	if facts == nil {
		facts = map[string][]string{}
	}
	yaml := string(buildDeploymentYAML("", deploymentID, ""))
	if i := strings.Index(yaml, "capacityRequirements:"); i >= 0 {
		names := map[string]string{"memory": "capacity.memoryBytes", "storage": "capacity.storageBytes", "cores": "capacity.cores"}
		for _, m := range servedCapacity.FindAllStringSubmatch(yaml[i:], -1) {
			v, _ := strconv.ParseFloat(m[2], 64)
			facts[names[m[1]]] = []string{strconv.FormatFloat(v*binaryUnits[m[3]], 'f', -1, 64)}
		}
	}
	probeTimeFacts(deploymentID, facts)
	miafClientsMu.RLock()
	capabilities := miafClients[owner].Capabilities
	miafClientsMu.RUnlock()
	if cores, ok := getFieldValues(capabilities, "properties.cpus.*.cores"); ok {
		best := -1.0
		for _, c := range cores {
			if f, isNum := c.(float64); isNum && f > best {
				best = f
			}
		}
		if best >= 0 {
			facts["reported.cores"] = []string{strconv.FormatFloat(best, 'f', -1, 64)}
		}
	}
	return facts
}

// rootOnlyKeysVerdict: "pass" when every key matching rule.RootOnlyKeys is at
// the root of the body, what is wrong when one is nested, "" (no verdict) when
// no key matches anywhere.
func rootOnlyKeysVerdict(rule ValidationRule, body map[string]interface{}) string {
	re, err := regexp.Compile(rule.RootOnlyKeys)
	if err != nil {
		return ""
	}
	found := false
	var nested []string
	var walk func(v interface{}, path string, depth int)
	walk = func(v interface{}, path string, depth int) {
		switch t := v.(type) {
		case map[string]interface{}:
			for k, child := range t {
				p := k
				if path != "" {
					p = path + "." + k
				}
				if re.MatchString(k) {
					found = true
					if depth > 0 {
						nested = append(nested, p)
					}
				}
				walk(child, p, depth+1)
			}
		case []interface{}:
			for i, child := range t {
				walk(child, fmt.Sprintf("%s.%d", path, i), depth+1)
			}
		}
	}
	walk(body, "", 0)
	if !found {
		return ""
	}
	if len(nested) > 0 {
		sort.Strings(nested)
		return fmt.Sprintf("%s (found below the root: %s)", rule.Description, strings.Join(nested, ", "))
	}
	return "pass"
}

// prefixedKeys returns the keys of the object at rule.Field that start with rule.KeyPrefix.
func prefixedKeys(body map[string]interface{}, rule ValidationRule) []string {
	obj, _ := getFieldValue(body, rule.Field)
	m, _ := obj.(map[string]interface{})
	var keys []string
	for k := range m {
		if strings.HasPrefix(k, rule.KeyPrefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// valueKind names a label value's kind as valuesOneOf lists it.
func valueKind(v interface{}) string {
	switch t := v.(type) {
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "boolean"
	case []interface{}:
		kind := ""
		for _, item := range t {
			k := valueKind(item)
			if k != "string" && k != "number" || kind != "" && k != kind {
				return "mixed array"
			}
			kind = k
		}
		if kind == "" {
			return "string[]" // an empty array is an array of strings (and of numbers)
		}
		return kind + "[]"
	}
	return fmt.Sprintf("%T", v)
}

func applyRule(rule ValidationRule, body map[string]interface{}) *ValidationError {
	if rule.KeyPrefix != "" {
		obj, _ := getFieldValue(body, rule.Field)
		m, _ := obj.(map[string]interface{})
		for _, key := range prefixedKeys(body, rule) {
			if rule.Pattern != "" {
				if re, err := regexp.Compile(rule.Pattern); err == nil && !re.MatchString(key) {
					return &ValidationError{RuleID: rule.RuleID, Error: fmt.Sprintf("property name '%s' does not match %s", key, rule.Pattern)}
				}
			}
			if rule.Type == "object" {
				if _, ok := m[key].(map[string]interface{}); !ok {
					return &ValidationError{RuleID: rule.RuleID, Error: fmt.Sprintf("%s must be an object, got %T", key, m[key])}
				}
			}
		}
		return nil
	}
	if rule.RequiredIf != "" {
		if _, parentExists := getFieldValues(body, rule.RequiredIf); !parentExists {
			return nil // parent object not present at all — this rule doesn't apply
		}
	}

	fieldValues, exists := getFieldValues(body, rule.Field)

	// Check if required field is missing
	if rule.Required && !exists {
		return &ValidationError{
			RuleID: rule.RuleID,
			Error:  fmt.Sprintf("%s is required", rule.Field),
		}
	}

	if !exists {
		return nil // Field not required and not present - OK
	}

	for _, fieldValue := range fieldValues {
		switch rule.Type {
		case "string":
			strValue, ok := fieldValue.(string)
			if !ok {
				return &ValidationError{
					RuleID: rule.RuleID,
					Error:  fmt.Sprintf("%s must be a string, got %T", rule.Field, fieldValue),
				}
			}

			if rule.MinLength > 0 && len(strValue) < rule.MinLength {
				return &ValidationError{
					RuleID: rule.RuleID,
					Error:  fmt.Sprintf("%s must be at least %d characters", rule.Field, rule.MinLength),
				}
			}

			if rule.Value != nil && strValue != rule.Value {
				return &ValidationError{
					RuleID: rule.RuleID,
					Error:  fmt.Sprintf("%s must be '%v', got '%s'", rule.Field, rule.Value, strValue),
				}
			}

			if len(rule.Enum) > 0 && !containsString(rule.Enum, strValue) {
				return &ValidationError{
					RuleID: rule.RuleID,
					Error:  fmt.Sprintf("%s must be one of %v, got '%s'", rule.Field, rule.Enum, strValue),
				}
			}

			if rule.Pattern != "" {
				if re, err := regexp.Compile(rule.Pattern); err == nil && !re.MatchString(strValue) {
					return &ValidationError{RuleID: rule.RuleID, Error: fmt.Sprintf("%s has a form the specification does not allow: '%s'", rule.Field, strValue)}
				}
			}

		case "array":
			arr, ok := fieldValue.([]interface{})
			if !ok {
				return &ValidationError{
					RuleID: rule.RuleID,
					Error:  fmt.Sprintf("%s must be an array, got %T", rule.Field, fieldValue),
				}
			}
			if rule.MinItems > 0 && len(arr) < rule.MinItems {
				return &ValidationError{
					RuleID: rule.RuleID,
					Error:  fmt.Sprintf("%s must have at least %d items, got %d", rule.Field, rule.MinItems, len(arr)),
				}
			}
			for _, item := range arr {
				if err := validateArrayItem(rule, item); err != nil {
					return err
				}
			}
			for _, wanted := range rule.ItemsInclude {
				found := false
				for _, item := range arr {
					if s, ok := item.(string); ok && s == wanted {
						found = true
						break
					}
				}
				if !found {
					return &ValidationError{RuleID: rule.RuleID, Error: fmt.Sprintf("%s must include %q", rule.Field, wanted)}
				}
			}

		case "object":
			obj, ok := fieldValue.(map[string]interface{})
			if !ok {
				return &ValidationError{
					RuleID: rule.RuleID,
					Error:  fmt.Sprintf("%s must be an object, got %T", rule.Field, fieldValue),
				}
			}
			if rule.MinItems > 0 && len(obj) < rule.MinItems {
				return &ValidationError{RuleID: rule.RuleID, Error: fmt.Sprintf("%s must have at least %d entries, got %d", rule.Field, rule.MinItems, len(obj))}
			}
			if len(rule.ValuesOneOf) > 0 {
				keys := make([]string, 0, len(obj))
				for k := range obj {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, k := range keys {
					if kind := valueKind(obj[k]); !containsString(rule.ValuesOneOf, kind) {
						return &ValidationError{RuleID: rule.RuleID, Error: fmt.Sprintf("%s.%s is a %s; allowed: %v", rule.Field, k, kind, rule.ValuesOneOf)}
					}
				}
			}

		case "number":
			if _, ok := fieldValue.(float64); !ok {
				return &ValidationError{
					RuleID: rule.RuleID,
					Error:  fmt.Sprintf("%s must be a number, got %T", rule.Field, fieldValue),
				}
			}

		case "boolean":
			b, ok := fieldValue.(bool)
			if !ok {
				return &ValidationError{
					RuleID: rule.RuleID,
					Error:  fmt.Sprintf("%s must be a boolean, got %T", rule.Field, fieldValue),
				}
			}
			if want, isBool := rule.Value.(bool); isBool && b != want {
				return &ValidationError{RuleID: rule.RuleID, Error: fmt.Sprintf("%s must be %v, got %v", rule.Field, want, b)}
			}
		}
	}

	return nil
}

func getFieldValue(data interface{}, path string) (interface{}, bool) {
	values, exists := getFieldValues(data, path)
	if !exists || len(values) == 0 {
		return nil, false
	}
	return values[0], true
}

func getFieldValues(data interface{}, path string) ([]interface{}, bool) {
	if path == "" {
		return []interface{}{data}, true
	}

	values, missing := collectFieldValues(data, strings.Split(path, "."))
	if missing {
		return nil, false
	}
	return values, true
}

func collectFieldValues(data interface{}, parts []string) ([]interface{}, bool) {
	if len(parts) == 0 {
		return []interface{}{data}, false
	}

	part := parts[0]
	switch typed := data.(type) {
	case map[string]interface{}:
		next, exists := typed[part]
		if !exists {
			return nil, true
		}
		return collectFieldValues(next, parts[1:])
	case []interface{}:
		if part == "*" {
			if len(typed) == 0 {
				return nil, false
			}

			var values []interface{}
			missing := false
			for _, item := range typed {
				itemValues, itemMissing := collectFieldValues(item, parts[1:])
				if itemMissing {
					missing = true
				}
				values = append(values, itemValues...)
			}
			return values, missing
		}

		index := -1
		if _, err := fmt.Sscanf(part, "%d", &index); err != nil || index < 0 || index >= len(typed) {
			return nil, true
		}
		return collectFieldValues(typed[index], parts[1:])
	default:
		return nil, true
	}
}

// validateArrayItem checks ONE element of an array-typed field (called once
// per element, from applyRule's "array" case) against the rule's ItemsType
// (every element must be a string/object/number) and ItemsEnum (every
// element must be one of a fixed set of allowed strings, e.g. the device
// expectation that supportedDeploymentTypes[] holds helm, compose or custom). It does not
// look at nested fields inside object items — a requirement like "every
// cpus[] entry needs its own cores field" is a separate, independent rule
// with a wildcard path (see applyRule's comment), not something this
// function is responsible for.
func validateArrayItem(rule ValidationRule, item interface{}) *ValidationError {
	if rule.ItemsType != "" {
		switch rule.ItemsType {
		case "string":
			if _, ok := item.(string); !ok {
				return &ValidationError{
					RuleID: rule.RuleID,
					Error:  fmt.Sprintf("%s items must be strings, got %T", rule.Field, item),
				}
			}
		case "object":
			if _, ok := item.(map[string]interface{}); !ok {
				return &ValidationError{
					RuleID: rule.RuleID,
					Error:  fmt.Sprintf("%s items must be objects, got %T", rule.Field, item),
				}
			}
		case "number":
			if _, ok := item.(float64); !ok {
				return &ValidationError{
					RuleID: rule.RuleID,
					Error:  fmt.Sprintf("%s items must be numbers, got %T", rule.Field, item),
				}
			}
		}
	}

	if len(rule.ItemsEnum) > 0 {
		strValue, ok := item.(string)
		if !ok || !containsString(rule.ItemsEnum, strValue) {
			return &ValidationError{
				RuleID: rule.RuleID,
				Error:  fmt.Sprintf("%s items must be one of %v, got '%v'", rule.Field, rule.ItemsEnum, item),
			}
		}
	}

	return nil
}

func containsString(values []string, candidate string) bool {
	for _, value := range values {
		if value == candidate {
			return true
		}
	}
	return false
}

func validationErrorResponse(endpointKey string, errors []ValidationError) (int, interface{}) {
	endpoint, exists := assertionsConfig.Endpoints[endpointKey]
	if !exists || endpoint.ValidationErrorKey == "" {
		return 422, ResponseError{Status: "validation_failed", Errors: errors}
	}

	spec, exists := assertionsConfig.ErrorResponses[endpoint.ValidationErrorKey]
	if !exists {
		return 422, ResponseError{Status: "validation_failed", Errors: errors}
	}

	if spec.Format == "error_string" {
		return spec.StatusCode, ResponseError{Error: errors[0].Error}
	}

	status := spec.Status
	if status == "" {
		status = "validation_failed"
	}
	return spec.StatusCode, ResponseError{
		Status: status,
		Errors: errors,
	}
}

func isRejectedCertificate(certificate string) bool {
	return containsString(assertionsConfig.RejectedCertificates, certificate)
}

func validateContentDigest(body []byte, headerValue string) bool {
	headerValue = strings.TrimSpace(headerValue)
	if headerValue == "" {
		return false
	}

	sum := sha256.Sum256(body)
	expectedBase64 := base64.StdEncoding.EncodeToString(sum[:])

	if headerValue == expectedBase64 {
		return true
	}

	if strings.HasPrefix(strings.ToLower(headerValue), "sha-256=") {
		digestValue := strings.TrimSpace(headerValue[len("sha-256="):])
		digestValue = strings.Trim(digestValue, ":")
		return digestValue == expectedBase64
	}

	return false
}

func loadServerCACertificate() (string, error) {
	caCertPath := filepath.Join("utils", "certs", "ca-cert.pem")
	data, err := os.ReadFile(caCertPath)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// normalizeCertificateString strips everything from a PEM certificate string
// that doesn't affect its actual identity — the "-----BEGIN/END
// CERTIFICATE-----" markers, line breaks, and surrounding whitespace —
// leaving just the base64 payload as one unbroken string. It exists so two
// PEM certs can be compared for "is this the same certificate" with a plain
// string equality check, even if one came with Windows line endings, extra
// blank lines, or different line-wrapping than the other (its one caller
// uses it to check whether a client-supplied CA cert matches the server's
// own known CA cert).
func normalizeCertificateString(cert string) string {
	cert = strings.TrimSpace(cert)
	if strings.Contains(cert, "-----BEGIN CERTIFICATE-----") {
		lines := strings.Split(cert, "\n")
		var normalized strings.Builder
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "-----BEGIN") || strings.HasPrefix(line, "-----END") {
				continue
			}
			normalized.WriteString(line)
		}
		return normalized.String()
	}
	return strings.ReplaceAll(cert, "\n", "")
}

// ===== RFC 9421 HTTP MESSAGE SIGNATURE VERIFICATION =====

// replayWindow is how far into the past or future a `created` timestamp may be.
const replayWindow = 5 * time.Minute

// SignatureInputParams holds parsed fields from the Signature-Input header.
// e.g. sig1=("@method" "@target-uri" "content-digest");created=1680575171;keyid="my-key"
type SignatureInputParams struct {
	Label      string   // "sig1"
	Components []string // ["@method", "@target-uri", "content-digest"]
	Created    int64    // Unix timestamp
	KeyID      string
}

// parseSignatureInput parses the first sig label in the Signature-Input header.
func parseSignatureInput(headerValue string) (*SignatureInputParams, error) {
	headerValue = strings.TrimSpace(headerValue)
	if headerValue == "" {
		return nil, fmt.Errorf("Signature-Input header is empty")
	}

	// Find label and rest: "sig1=(..."
	eqIdx := strings.Index(headerValue, "=(")
	if eqIdx < 0 {
		return nil, fmt.Errorf("Signature-Input malformed: no '=(' found")
	}
	label := strings.TrimSpace(headerValue[:eqIdx])

	rest := headerValue[eqIdx+1:]

	// Extract the component list inside (...)
	closeIdx := strings.Index(rest, ")")
	if closeIdx < 0 {
		return nil, fmt.Errorf("Signature-Input malformed: no closing ')' found")
	}
	componentStr := rest[1:closeIdx] // strip outer parens
	params := rest[closeIdx+1:]      // ";created=...;keyid=..."

	// Parse component identifiers: strip quotes and spaces
	var components []string
	for _, raw := range strings.Fields(componentStr) {
		comp := strings.Trim(raw, `"`)
		components = append(components, comp)
	}

	// Parse key=value pairs after the component list
	si := &SignatureInputParams{Label: label, Components: components}
	for _, kv := range strings.Split(params, ";") {
		kv = strings.TrimSpace(kv)
		if strings.HasPrefix(kv, "created=") {
			val := strings.TrimPrefix(kv, "created=")
			if _, err := fmt.Sscanf(val, "%d", &si.Created); err != nil {
				return nil, fmt.Errorf("Signature-Input: invalid created value: %v", val)
			}
		} else if strings.HasPrefix(kv, "keyid=") {
			si.KeyID = strings.Trim(strings.TrimPrefix(kv, "keyid="), `"`)
		}
	}

	if si.Created == 0 {
		return nil, fmt.Errorf("Signature-Input: missing 'created' parameter")
	}
	return si, nil
}

// extractSigValue extracts the base64 value for a given label from the Signature header.
// e.g. "sig1=:<base64>:" -> base64 string
func extractSigValue(sigHeader, label string) ([]byte, error) {
	// Look for "label=:<b64>:"
	prefix := label + "=:"
	idx := strings.Index(sigHeader, prefix)
	if idx < 0 {
		return nil, fmt.Errorf("Signature header: label '%s' not found", label)
	}
	rest := sigHeader[idx+len(prefix):]
	endIdx := strings.Index(rest, ":")
	if endIdx < 0 {
		return nil, fmt.Errorf("Signature header: closing ':' not found for label '%s'", label)
	}
	b64 := rest[:endIdx]
	decoded, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("Signature header: base64 decode failed: %w", err)
	}
	return decoded, nil
}

// buildSignatureBase reconstructs the canonical signature base string per RFC 9421.
func buildSignatureBase(r *http.Request, components []string, sigInputHeader string) string {
	var sb strings.Builder
	for _, comp := range components {
		switch comp {
		case "@method":
			sb.WriteString(fmt.Sprintf("@method: %s\n", r.Method))
		case "@target-uri":
			scheme := "https"
			host := r.Host
			if host == "" {
				host = "localhost:3001"
			}
			uri := fmt.Sprintf("%s://%s%s", scheme, host, r.RequestURI)
			sb.WriteString(fmt.Sprintf("@target-uri: %s\n", uri))
		case "@authority":
			// RFC 9421: authority is the host[:port] component
			host := r.Host
			if host == "" {
				host = "localhost:3001"
			}
			sb.WriteString(fmt.Sprintf("@authority: %s\n", host))
		case "@request-target":
			sb.WriteString(fmt.Sprintf("@request-target: %s %s\n", strings.ToLower(r.Method), r.RequestURI))
		default:
			// Treat as HTTP header name (lowercase) - no quotes per RFC 9421
			val := r.Header.Get(comp)
			sb.WriteString(fmt.Sprintf("%s: %s\n", strings.ToLower(comp), val))
		}
	}
	// Append @signature-params line: RFC 9421 §2.5 requires only the value part (without "label=")
	// Strip the "label=" prefix from sigInputHeader to get just ("@method" ...);created=...
	sigParamsValue := sigInputHeader
	if eqIdx := strings.Index(sigInputHeader, "=("); eqIdx >= 0 {
		sigParamsValue = sigInputHeader[eqIdx+1:]
	}
	sb.WriteString(fmt.Sprintf("@signature-params: %s", sigParamsValue))
	return sb.String()
}

// verifyRFC9421Signature performs full RFC 9421 signature verification using
// the htmsig library (same library the device agent uses for signing).
// certPEM is the PEM-encoded X.509 certificate (or base64-encoded PEM) of the signer.
// bodyBytes may be nil for GET requests.
func verifyRFC9421Signature(r *http.Request, certPEM string, bodyBytes []byte) error {
	// 1. Signature-Input must be present — if not, it's a missing signature (401)
	if r.Header.Get("Signature-Input") == "" {
		return fmt.Errorf("Signature missing: Signature-Input header not present")
	}

	// 2. Validate Content-Digest if body is present (must come after Signature-Input
	//    presence check, but before htmsig verification — empty/missing digest → 400)
	if len(bodyBytes) > 0 {
		digestHeader := r.Header.Get("Content-Digest")
		if digestHeader == "" || !validateContentDigest(bodyBytes, digestHeader) {
			return fmt.Errorf("Content-Digest mismatch or missing")
		}
	}

	// 3. Extract public key from stored certificate
	publicKey, err := extractPublicKeyFromCertPEM(certPEM)
	if err != nil {
		return fmt.Errorf("failed to extract public key from client cert: %w", err)
	}

	// 4. Use htmsig library verifier with a static key resolver
	resolver := htmsighttp.StaticKeyResolver(publicKey)
	verifier := htmsighttp.NewVerifier(resolver, htmsighttp.WithValidateExpires(false))
	if err := verifier.VerifyRequest(context.Background(), r); err != nil {
		return fmt.Errorf("RFC9421 signature verification failed: %w", err)
	}
	return nil
}

// extractPublicKeyFromCertPEM parses X.509 certificate in various formats:
// - Base64-encoded PEM (device-agent sends this in JSON)
// - Plain PEM format
// - Base64-encoded DER (raw binary)
func extractPublicKeyFromCertPEM(certPEM string) (interface{}, error) {
	cert, err := parseClientCert(certPEM)
	if err != nil {
		return nil, err
	}
	return cert.PublicKey, nil
}

// parseClientCert decodes a client certificate that may arrive as raw PEM,
// base64-encoded PEM, or base64-encoded DER, and returns the parsed cert.
func parseClientCert(certPEM string) (*x509.Certificate, error) {
	var certBytes []byte

	if decoded, err := base64.StdEncoding.DecodeString(certPEM); err == nil {
		if block, _ := pem.Decode(decoded); block != nil {
			certBytes = block.Bytes
		} else {
			certBytes = decoded
		}
	} else if block, _ := pem.Decode([]byte(certPEM)); block != nil {
		certBytes = block.Bytes
	} else {
		return nil, fmt.Errorf("cert is not base64, PEM, or valid format")
	}

	cert, err := x509.ParseCertificate(certBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to parse X.509 certificate: %w", err)
	}
	return cert, nil
}

// signatureAuthError returns a spec-compliant 401 response body.
func signatureAuthError(msg string) ResponseError {
	return ResponseError{
		Error:   "Signature verification failed. Ensure you are signing with the correct X.509 private key.",
		Message: msg,
	}
}

func deploymentKey(clientID, deploymentID string) string {
	return clientID + ":" + deploymentID
}

const defaultDeploymentID = "a3e2f5dc-912e-494f-8395-52cf3769bc06"

func ensureDefaultDeployment(clientID string) {
	ensureDeployment(clientID, defaultDeploymentID)
}

// ensureDeployment registers a DeploymentData entry for an arbitrary
// deploymentID if one doesn't already exist, so status-history tracking
// works consistently regardless of how the deployment was assigned
// (onboarding default, or the test-control desired-state endpoint below).
func ensureDeployment(clientID, deploymentID string) {
	key := deploymentKey(clientID, deploymentID)
	if _, exists := deployments[key]; exists {
		return
	}

	deployments[key] = DeploymentData{
		ID:            deploymentID,
		ClientID:      clientID,
		StatusHistory: []interface{}{},
	}
}

func quoteETag(value string) string {
	return `"` + value + `"`
}

func normalizeETag(value string) string {
	return strings.Trim(strings.TrimSpace(value), `"`)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return fmt.Sprintf("%x", sum[:])
}

// sampleApp describes a known, real sample application (backed by an actual
// compose.yaml served by this mock server) that the test-control endpoint can
// assign in place of the generic defaultDeploymentID. Unknown/custom
// deploymentIDs (including defaultDeploymentID) fall back to the original
// generic deployment-template.yaml, unchanged.
type sampleApp struct {
	TemplateFile    string
	ComponentName   string
}

const (
	sampleAppADeploymentID = "b7f1c3a0-1a2b-4c3d-9e5f-6a7b8c9d0e1a"
	sampleAppBDeploymentID = "c8e2d4b1-2b3c-5d4e-0f6a-7b8c9d0e1f2b"
)

var sampleApps = map[string]sampleApp{
	sampleAppADeploymentID: {
		TemplateFile:    "manifests/deployment-template-app-a.yaml",
		ComponentName:   "sample-app-a",
	},
	sampleAppBDeploymentID: {
		TemplateFile:    "manifests/deployment-template-app-b.yaml",
		ComponentName:   "sample-app-b",
	},
}

func requestBaseURL(r *http.Request) string {
	return "https://" + r.Host
}

// The default deployment's component is an OCI reference (rc.3 has no
// packageLocation). The placeholder below is schema-valid but not pullable;
// set CTT_SAMPLE_REPOSITORY / CTT_SAMPLE_REVISION to an artifact the device
// under test can reach to exercise a real installation.
const (
	defaultSampleRepository = "oci://registry.example.com/margo-ctt/compose-sample"
	defaultSampleRevision   = "1.0.0"
	// defaultProbeRegistry: where push-probes.sh put the probe workloads. The
	// placeholder cannot be pulled; set CTT_PROBE_REGISTRY to run the probe scenarios.
	defaultProbeRegistry = "oci://registry.example.com/margo-ctt"
)

func envOr(name, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return fallback
}

// buildDeploymentYAML renders the ApplicationDeployment for deploymentID,
// assigned to deviceID. The output is a pure function of its inputs and the
// process environment, so the digest in the manifest always matches what the
// content-addressed endpoints serve.
func buildDeploymentYAML(deviceID, deploymentID, baseURL string) []byte {
	_ = baseURL
	templateFile := "manifests/deployment-template.yaml"
	if app, ok := sampleApps[deploymentID]; ok {
		templateFile = app.TemplateFile
	} else if f, ok := fixtureDeployments[deploymentID]; ok {
		templateFile = f
	}

	templateBytes, err := os.ReadFile(templateFile)
	if err != nil {
		log.Printf("[DeploymentYAML] Warning: could not read %s: %v — using empty manifest", templateFile, err)
		return []byte{}
	}
	return []byte(strings.NewReplacer(
		"{{deploymentId}}", deploymentID,
		"{{deviceId}}", deploymentDeviceID(deviceID, deploymentID),
		"{{repository}}", envOr("CTT_SAMPLE_REPOSITORY", defaultSampleRepository),
		"{{revision}}", envOr("CTT_SAMPLE_REVISION", defaultSampleRevision),
		"{{probeRegistry}}", strings.TrimSuffix(envOr("CTT_PROBE_REGISTRY", defaultProbeRegistry), "/"),
		"{{cttRegistry}}", cttRegistryURL(),
		"{{cpuCores}}", deploymentCPUCores(deviceID, deploymentID),
	).Replace(string(templateBytes)))
}

func buildBundleArchive(clientID string, deploymentIDs []string, baseURL string) ([]byte, error) {
	var archive bytes.Buffer

	gzipWriter := gzip.NewWriter(&archive)
	tarWriter := tar.NewWriter(gzipWriter)

	for _, deploymentID := range deploymentIDs {
		content := buildDeploymentYAML(clientID, deploymentID, baseURL)
		header := &tar.Header{
			Name: fmt.Sprintf("%s.yaml", deploymentID),
			Mode: 0600,
			Size: int64(len(content)),
		}
		if err := tarWriter.WriteHeader(header); err != nil {
			return nil, err
		}
		if _, err := tarWriter.Write(content); err != nil {
			return nil, err
		}
	}

	if err := tarWriter.Close(); err != nil {
		return nil, err
	}
	if err := gzipWriter.Close(); err != nil {
		return nil, err
	}

	return archive.Bytes(), nil
}

// buildStateManifest builds the desired-state manifest body this mock WFM
// serves from GET /clients/{clientId}/deployments (the legacy, RFC-9421-flow
// shape — see buildStateManifestMIAF in management_interface_server.go for the MIAF-shaped
// sibling with clientId-free URLs). It returns three things: the manifest as
// a map ready to JSON-encode, the manifest's own ETag (its sha256, per
// MI-015 — computed by re-marshaling and hashing the exact bytes that will
// be sent), and an error if anything failed along the way.
//
// If there are zero deploymentIDs, `bundle` is left as an explicit nil (MI-009
// requires the field be present-but-null, not omitted, in that case — the
// zero value of the `interface{}` below already serializes to JSON `null`).
// Otherwise it builds one tar.gz bundle containing every deployment's YAML
// (buildBundleArchive), hashes it for bundle.digest, and separately hashes
// each individual deployment's YAML for that deployment's own digest — both
// digests are content-addresses: the URL a client fetches by is literally
// "/.../sha256:<digest>", so whatever bytes get served at that URL MUST hash
// to the digest named here, or the client is required to reject them.
func buildStateManifest(clientID string, deploymentIDs []string, manifestVersion int, baseURL string) (map[string]interface{}, string, error) {
	refs := make([]interface{}, 0, len(deploymentIDs))
	bundle := interface{}(nil)

	if len(deploymentIDs) > 0 {
		bundleBytes, err := buildBundleArchive(clientID, deploymentIDs, baseURL)
		if err != nil {
			return nil, "", err
		}

		bundleDigest := sha256Hex(bundleBytes)
		bundle = map[string]interface{}{
			"mediaType": "application/vnd.margo.bundle.v1+tar+gzip",
			"digest":    "sha256:" + bundleDigest,
			"sizeBytes": len(bundleBytes),
			"url":       fmt.Sprintf("/api/v1/clients/%s/bundles/sha256:%s", clientID, bundleDigest),
		}

		for _, deploymentID := range deploymentIDs {
			yamlBytes := buildDeploymentYAML(clientID, deploymentID, baseURL)
			deploymentDigest := sha256Hex(yamlBytes)
			refs = append(refs, map[string]interface{}{
				"deploymentId": deploymentID,
				"digest":       "sha256:" + deploymentDigest,
				"sizeBytes":    len(yamlBytes),
				"url":          fmt.Sprintf("/api/v1/clients/%s/deployments/%s/sha256:%s", clientID, deploymentID, deploymentDigest),
			})
		}
	}

	manifest := map[string]interface{}{
		"manifestVersion": manifestVersion,
		"bundle":          bundle,
		"deployments":     refs,
	}

	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return nil, "", err
	}

	return manifest, sha256Hex(manifestBytes), nil
}

func acceptsManifest(headerValue string) bool {
	headerValue = strings.TrimSpace(headerValue)
	if headerValue == "" {
		return true
	}

	return strings.Contains(headerValue, "application/vnd.margo.manifest.v1+json") ||
		strings.Contains(headerValue, "*/*")
}

// ===== HTTP HANDLERS =====

// GET /health
func handleHealth(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, 200, map[string]interface{}{
		"status":    "ok",
		"timestamp": time.Now().UTC(),
	})
}

// GET /api/v1/discovery
func handleDiscovery(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, 200, map[string]interface{}{
		"name":     "Mock WFM Server for Device Supplier",
		"version":  "1.0.0-rc.2",
		"persona":  "device_supplier",
		"spec_url": "https://raw.githubusercontent.com/margo/specification/pre-draft/system-design/specification/margo-management-interface/workload-management-api-1.0.0-rc.2.yaml",
		"endpoints": []string{
			"GET  /api/v1/onboarding/certificate",
			"POST /api/v1/onboarding",
			"POST /api/v1/clients/{clientId}/capabilities/{deviceId}",
			"PUT  /api/v1/clients/{clientId}/capabilities/{deviceId}",
			"GET  /api/v1/clients/{clientId}/deployments",
			"GET  /api/v1/clients/{clientId}/bundles/{digest}",
			"GET  /api/v1/clients/{clientId}/deployments/{deploymentId}/{digest}",
			"POST /api/v1/clients/{clientId}/deployments/{deploymentId}/status",
		},
	})
}

func handleGetCertificate(w http.ResponseWriter, r *http.Request) {
	// Load and return the actual CA certificate from disk
	caCertPath := "./certs/ca-cert.pem"
	caCertBytes, err := os.ReadFile(caCertPath)
	if err != nil {
		log.Printf("⚠ Failed to read CA certificate from %s: %v", caCertPath, err)
		respondJSON(w, 500, ResponseError{Error: "Failed to read CA certificate"})
		return
	}
	
	// Return the PEM certificate as string
	respondJSON(w, 200, map[string]string{
		"certificate": string(caCertBytes),
	})
}


// POST /api/v1/onboarding - Device onboarding (validates using assertions.json)
// NOTE: Onboarding does NOT require signature verification - device is unknown at this point
func handleOnboarding(w http.ResponseWriter, r *http.Request) {
	log.Printf("[Onboarding] 📨 Request received from %s", r.RemoteAddr)
	
	// Read body first (needed for validation)
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		respondJSON(w, 400, ResponseError{Error: "Invalid request body"})
		return
	}
	defer r.Body.Close()

	// Parse body early so we can extract the client cert for validation
	var body map[string]interface{}
	if err := json.Unmarshal(bodyBytes, &body); err != nil {
		respondJSON(w, 400, ResponseError{Error: "Invalid JSON body"})
		return
	}

	// For onboarding, the client's cert is in the request body (NO SIGNATURE VERIFICATION)
	certRaw, _ := body["certificate"].(string)
	if certRaw == "" {
		respondJSON(w, 400, ResponseError{Error: "certificate field is required"})
		return
	}

	// Check the blocklist before format validity: a blocklisted value should be
	// rejected as "not trusted" (403) even if it isn't itself a well-formed
	// certificate — format-validity is a separate, lower-priority concern.
	if isRejectedCertificate(certRaw) {
		respondJSON(w, 403, ResponseError{Error: "Client rejected"})
		return
	}

	// Reject certificates that aren't structurally valid X.509 (e.g. plaintext
	// garbage). Reuses the same parser the signature path
	// uses (extractPublicKeyFromCertPEM), so accepted formats stay consistent
	// across onboarding and authenticated endpoints.
	if _, err := extractPublicKeyFromCertPEM(certRaw); err != nil {
		respondJSON(w, 400, ResponseError{Error: "Invalid certificate format or structure", Message: err.Error()})
		return
	}

	// MI-004: the device certificate MUST conform to RFC 5280.
	if reason := certRFC5280Violation(certRaw); reason != "" {
		respondJSON(w, 422, ResponseError{Error: "certificate does not conform to RFC 5280", Message: reason})
		return
	}

	// Optionally accept the WFM root CA certificate from the client during onboarding
	caCertRaw, _ := body["caCertificate"].(string)
	if caCertRaw != "" {
		serverCACert, err := loadServerCACertificate()
		if err != nil {
			log.Printf("[Onboarding] failed to read server root CA certificate: %v", err)
			respondJSON(w, 500, ResponseError{Error: "internal server error"})
			return
		}
		if normalizeCertificateString(caCertRaw) != normalizeCertificateString(serverCACert) {
			respondJSON(w, 400, ResponseError{Error: "caCertificate does not match server root CA certificate"})
			return
		}
	}

	// NOTE: Per Margo spec and Eclipse Symphony implementation, signature verification
	// is NOT performed on onboarding. Onboarding only validates the request structure
	// and certificate state. Signature verification is enforced on authenticated endpoints
	// (capabilities, deployments, status) after device registration.

	// VALIDATE USING ASSERTIONS FROM JSON
	errors := validateRequest("POST_onboarding", body)
	if len(errors) > 0 {
		statusCode, payload := validationErrorResponse("POST_onboarding", errors)
		respondJSON(w, statusCode, payload)
		return
	}

	// Create new client
	mu.Lock()
	clientID := uuid.New().String()
	clients[clientID] = ClientData{
		ID:              clientID,
		Certificate:     certRaw,
		OnboardedAt:     time.Now().UTC(),
		DeploymentsData: []string{defaultDeploymentID},
		ManifestVersion: 1,
	}
	ensureDefaultDeployment(clientID)
	mu.Unlock()

	// Persist to disk
	if err := saveClientsToFile(); err != nil {
		log.Printf("[Onboarding] ⚠ Failed to persist client: %v", err)
	}
	if err := saveDeploymentsToFile(); err != nil {
		log.Printf("[Onboarding] ⚠ Failed to persist deployments: %v", err)
	}

	log.Printf("[Onboarding] ✅ Device accepted: %s", clientID)

	respondJSON(w, 201, map[string]interface{}{"clientId": clientID})
}

// POST /api/v1/clients/{clientId}/capabilities - Validates using assertions.json
func handlePostCapabilities(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	clientID := vars["clientId"]

	log.Printf("[Capabilities] 📨 Request received for client: %s from %s", clientID, r.RemoteAddr)

	// Validate client exists and retrieve cert for signature verification
	mu.RLock()
	client, exists := clients[clientID]
	mu.RUnlock()

	if !exists {
		log.Printf("[Capabilities] ⚠ Client not found: %s", clientID)
		respondJSON(w, 404, ResponseError{Error: fmt.Sprintf("Client not found: %s", clientID)})
		return
	}

	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		respondJSON(w, 400, ResponseError{Error: "Invalid request body"})
		return
	}
	defer r.Body.Close()

	// RFC 9421: verify Content-Digest and signature
	if err := verifyRFC9421Signature(r, client.Certificate, bodyBytes); err != nil {
		log.Printf("[Capabilities] Signature verification failed for %s: %v", clientID, err)
		if strings.Contains(err.Error(), "Content-Digest") {
			respondJSON(w, 400, ResponseError{Error: "Missing or invalid content-digest header"})
			return
		}
		respondJSON(w, 401, signatureAuthError(err.Error()))
		return
	}

	var body map[string]interface{}
	if err := json.Unmarshal(bodyBytes, &body); err != nil {
		respondJSON(w, 400, ResponseError{Error: "Invalid JSON body"})
		return
	}

	// VALIDATE USING ASSERTIONS FROM JSON
	errors := validateRequest("PUT_capabilities", body)
	if len(errors) > 0 {
		statusCode, payload := validationErrorResponse("PUT_capabilities", errors)
		respondJSON(w, statusCode, payload)
		return
	}

	// Store capabilities
	mu.Lock()
	client = clients[clientID]
	client.Capabilities = body
	clients[clientID] = client
	mu.Unlock()

	log.Printf("[Capabilities] Accepted for client: %s", clientID)

	respondJSON(w, 201, map[string]string{"status": "capabilities_received"})
}

// PUT /api/v1/clients/{clientId}/capabilities
func handlePutCapabilities(w http.ResponseWriter, r *http.Request) {
	// Same validation as POST
	handlePostCapabilities(w, r)
}

// GET /api/v1/clients/{clientId}/deployments
func handleGetDeployments(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	clientID := vars["clientId"]

	log.Printf("[Deployments] 📨 GET request received for client: %s from %s", clientID, r.RemoteAddr)

	// Validate client exists and retrieve cert
	mu.RLock()
	client, exists := clients[clientID]
	mu.RUnlock()

	if !exists {
		log.Printf("[Deployments] ⚠ Client not found: %s", clientID)
		respondJSON(w, 404, ResponseError{Error: fmt.Sprintf("Client not found: %s", clientID)})
		return
	}

	// Check Accept header
	log.Printf("[Deployments] Accept header: %s", r.Header.Get("Accept"))

	// RFC 9421 signature verification for GET operations
	if err := verifyRFC9421Signature(r, client.Certificate, nil); err != nil {
		log.Printf("[Deployments] Signature verification failed for %s: %v", clientID, err)
		respondJSON(w, 401, signatureAuthError(err.Error()))
		return
	}

	if !acceptsManifest(r.Header.Get("Accept")) {
		w.WriteHeader(406)
		return
	}

	manifestVersion := client.ManifestVersion
	if manifestVersion == 0 {
		manifestVersion = 1 // clients persisted before manifest versioning was added
	}
	manifest, etag, err := buildStateManifest(clientID, client.DeploymentsData, manifestVersion, requestBaseURL(r))
	if err != nil {
		respondJSON(w, 500, ResponseError{Error: "Failed to build deployment manifest"})
		return
	}

	// Negative-fixture path: a conformance test has asked us to serve a
	// deliberately non-conformant manifest for this client. Applied over the
	// correct manifest, then the ETag is recomputed so it still matches the
	// bytes we send.
	if client.NegativeFixture != FixtureNone {
		manifest = applyNegativeFixture(manifest, client.NegativeFixture)
		if b, mErr := json.Marshal(manifest); mErr == nil {
			etag = sha256Hex(b)
		}
		log.Printf("[Deployments] ⚠ negative fixture %q active for %s — serving a deliberately non-conformant manifest", client.NegativeFixture, clientID)
	}

	if normalizeETag(r.Header.Get("If-None-Match")) == etag {
		w.Header().Set("ETag", quoteETag(etag))
		w.WriteHeader(304)
		return
	}

	w.Header().Set("Content-Type", "application/vnd.margo.manifest.v1+json")
	w.Header().Set("ETag", quoteETag(etag))
	w.WriteHeader(200)
	json.NewEncoder(w).Encode(manifest)
}

// GET /api/v1/clients/{clientId}/bundles/{digest}
func handleGetBundle(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	clientID := vars["clientId"]
	digest := vars["digest"]

	mu.RLock()
	client, exists := clients[clientID]
	mu.RUnlock()

	if !exists {
		respondJSON(w, 404, ResponseError{Error: fmt.Sprintf("Client not found: %s", clientID)})
		return
	}

	// RFC 9421 signature verification for GET operations
	if err := verifyRFC9421Signature(r, client.Certificate, nil); err != nil {
		log.Printf("[Bundle] Signature verification failed for %s: %v", clientID, err)
		respondJSON(w, 401, signatureAuthError(err.Error()))
		return
	}

	bundleBytes, err := buildBundleArchive(clientID, client.DeploymentsData, requestBaseURL(r))
	if err != nil {
		respondJSON(w, 500, ResponseError{
			Error: "Failed to build deployment bundle",
		})
		return
	}

	expectedDigest := sha256Hex(bundleBytes)
	normalizedDigest := strings.TrimPrefix(digest, "sha256:")
	if normalizedDigest != expectedDigest {
		respondJSON(w, 404, ResponseError{
			Error: fmt.Sprintf("Bundle not found for digest: %s", digest),
		})
		return
	}

	if normalizeETag(r.Header.Get("If-None-Match")) == digest {
		w.Header().Set("ETag", quoteETag(digest))
		w.WriteHeader(304)
		return
	}

	w.Header().Set("Content-Type", "application/vnd.margo.bundle.v1+tar+gzip")
	w.Header().Set("ETag", quoteETag(digest))
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.WriteHeader(200)
	w.Write(bundleBytes)
}

// GET /api/v1/clients/{clientId}/deployments/{deploymentId}/{digest}
func handleGetDeploymentManifest(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	clientID := vars["clientId"]
	deploymentID := vars["deploymentId"]
	digest := vars["digest"]

	mu.RLock()
	client, exists := clients[clientID]
	mu.RUnlock()

	if !exists {
		respondJSON(w, 404, ResponseError{Error: fmt.Sprintf("Client not found: %s", clientID)})
		return
	}

	// RFC 9421 signature verification for GET operations
	if err := verifyRFC9421Signature(r, client.Certificate, nil); err != nil {
		log.Printf("[DeploymentManifest] Signature verification failed for %s: %v", clientID, err)
		respondJSON(w, 401, signatureAuthError(err.Error()))
		return
	}

	found := false
	for _, knownDeploymentID := range client.DeploymentsData {
		if knownDeploymentID == deploymentID {
			found = true
			break
		}
	}
	if !found {
		respondJSON(w, 404, ResponseError{
			Error: fmt.Sprintf("Deployment not found: %s", deploymentID),
		})
		return
	}

	yamlBytes := buildDeploymentYAML(clientID, deploymentID, requestBaseURL(r))
	expectedDigest := sha256Hex(yamlBytes)
	normalizedDigest := strings.TrimPrefix(digest, "sha256:")
	if normalizedDigest != expectedDigest {
		respondJSON(w, 404, ResponseError{
			Error: fmt.Sprintf("Deployment not found for digest: %s", digest),
		})
		return
	}

	if normalizeETag(r.Header.Get("If-None-Match")) == digest {
		w.Header().Set("ETag", quoteETag(digest))
		w.WriteHeader(304)
		return
	}

	w.Header().Set("Content-Type", "application/yaml")
	w.Header().Set("ETag", quoteETag(digest))
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.Header().Set("Vary", "Accept-Encoding")
	w.WriteHeader(200)
	w.Write(yamlBytes)
}

// POST /api/v1/clients/{clientId}/deployments/{deploymentId}/status - Validates using assertions.json
func handlePostStatus(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	clientID := vars["clientId"]
	deploymentID := vars["deploymentId"]

	// Validate client exists and retrieve cert
	mu.RLock()
	client, exists := clients[clientID]
	mu.RUnlock()

	if !exists {
		respondJSON(w, 404, ResponseError{Error: fmt.Sprintf("Client not found: %s", clientID)})
		return
	}

	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		respondJSON(w, 400, ResponseError{Error: "Invalid request body"})
		return
	}
	defer r.Body.Close()

	// RFC 9421: full signature verification using stored client cert
	if err := verifyRFC9421Signature(r, client.Certificate, bodyBytes); err != nil {
		log.Printf("[Status] Signature verification failed for %s: %v", clientID, err)
		if strings.Contains(err.Error(), "Content-Digest") {
			respondJSON(w, 400, ResponseError{Error: "Missing or invalid content-digest header"})
			return
		}
		respondJSON(w, 401, signatureAuthError(err.Error()))
		return
	}

	// Parse body
	var body map[string]interface{}
	if err := json.Unmarshal(bodyBytes, &body); err != nil {
		respondJSON(w, 400, ResponseError{Error: "Invalid JSON body"})
		return
	}

	if bodyDeploymentID, ok := getFieldValue(body, "deploymentId"); ok {
		if bodyDeploymentIDStr, ok := bodyDeploymentID.(string); !ok || bodyDeploymentIDStr != deploymentID {
			respondJSON(w, 422, ResponseError{
				Status: "validation_failed",
				Errors: []ValidationError{
					{RuleID: "status-path-001", Error: "deploymentId in body must match deploymentId in path"},
				},
			})
			return
		}
	}

	// VALIDATE USING ASSERTIONS FROM JSON
	errors := validateRequest("POST_status", body)
	if len(errors) > 0 {
		statusCode, payload := validationErrorResponse("POST_status", errors)
		respondJSON(w, statusCode, payload)
		return
	}

	// Store status update
	mu.Lock()
	deploymentMapKey := deploymentKey(clientID, deploymentID)
	deployment, depExists := deployments[deploymentMapKey]
	if !depExists {
		deployment = DeploymentData{
			ID:       deploymentID,
			ClientID: clientID,
		}
	}
	deployment.StatusHistory = append(deployment.StatusHistory, body)
	deployments[deploymentMapKey] = deployment
	mu.Unlock()

	log.Printf("[Status] Update for deployment %s under client %s", deploymentID, clientID)

	// Response per spec
	respondJSON(w, 200, map[string]string{
		"acknowledgement": "received",
	})
}

// ===== TEST-CONTROL ENDPOINT (NOT PART OF THE MARGO SPEC) =====
//
// handleTestSetDeployments lets the conformance test suite script an evolving
// desired-state timeline for a client — e.g. start empty, add a deployment,
// remove it again — so reconciliation behavior (manifestVersion progression,
// ETag invalidation, bundle/manifest changes) can be exercised and asserted
// on demand instead of relying on the fixed one-shot manifest every client
// gets at onboarding. Real device-agents under conformance test never call
// this; only our own test harness does, so it skips signature verification.
//
// It also accepts an optional "negativeFixture" naming a single spec violation
// to inject into this client's desired-state manifest (see negative_fixtures.go)
// — the mechanism the suite uses to verify "the client MUST reject X"
// requirements such as MARGO-DEV-MANAGEMENTINTERFACE-008.
func handleTestSetDeployments(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	clientID := vars["clientId"]

	mu.Lock()
	client, exists := clients[clientID]
	if !exists {
		mu.Unlock()
		respondJSON(w, 404, ResponseError{Error: fmt.Sprintf("Client not found: %s", clientID)})
		return
	}

	var body struct {
		DeploymentIDs   []string        `json:"deploymentIds"`
		NegativeFixture NegativeFixture `json:"negativeFixture,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		mu.Unlock()
		respondJSON(w, 400, ResponseError{Error: `Invalid JSON body: expected {"deploymentIds": [...], "negativeFixture"?: "<name>"}`})
		return
	}
	if !isKnownFixture(body.NegativeFixture) {
		mu.Unlock()
		respondJSON(w, 400, ResponseError{Error: fmt.Sprintf("Unknown negativeFixture: %q (see negative_fixtures.go)", body.NegativeFixture)})
		return
	}
	newIDs := body.DeploymentIDs
	if newIDs == nil {
		newIDs = []string{}
	}

	if client.ManifestVersion == 0 {
		client.ManifestVersion = 1 // clients persisted before manifest versioning was added
	}
	if !stringSetsEqual(client.DeploymentsData, newIDs) {
		client.ManifestVersion++
		client.DeploymentsData = newIDs
		for _, id := range newIDs {
			ensureDeployment(clientID, id)
		}
	}
	client.NegativeFixture = body.NegativeFixture
	clients[clientID] = client
	version := client.ManifestVersion
	mu.Unlock()

	if err := saveClientsToFile(); err != nil {
		log.Printf("[TestControl] ⚠ Failed to persist client: %v", err)
	}
	if err := saveDeploymentsToFile(); err != nil {
		log.Printf("[TestControl] ⚠ Failed to persist deployments: %v", err)
	}

	log.Printf("[TestControl] Client %s desired state set to %v (manifestVersion=%d, negativeFixture=%q)", clientID, newIDs, version, body.NegativeFixture)

	respondJSON(w, 200, map[string]interface{}{
		"clientId":        clientID,
		"deployments":     newIDs,
		"manifestVersion": version,
		"negativeFixture": body.NegativeFixture,
	})
}

// stringSetsEqual compares two string slices as unordered sets.
func stringSetsEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	counts := make(map[string]int, len(a))
	for _, v := range a {
		counts[v]++
	}
	for _, v := range b {
		counts[v]--
	}
	for _, c := range counts {
		if c != 0 {
			return false
		}
	}
	return true
}

// handleSampleAppFile serves the two real sample compose.yaml files (app-a,
// app-b) referenced by sampleApps' packageLocation. Not part of the Margo
// spec — plain static file serving, same as how a device-agent would fetch
// packageLocation from any external host (e.g. the default template's
// existing GitHub URL); no signature required.
func handleSampleAppFile(w http.ResponseWriter, r *http.Request) {
	app := mux.Vars(r)["app"]
	if app != "app-a" && app != "app-b" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/yaml")
	http.ServeFile(w, r, filepath.Join("sample-apps", app, "compose.yaml"))
}

// ===== RESPONSE HELPERS =====

// statusRecorder remembers the status code a handler answered with.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func respondJSON(w http.ResponseWriter, code int, payload interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(payload)
}

// ===== TLS CERTIFICATE HELPERS =====

// generateCASignedServerCert generates a server certificate signed by the CA certificate
func generateCASignedServerCert(caCertPath, caKeyPath, serverCertFile, serverKeyFile string) error {
	log.Printf("Generating server certificate signed by CA...")

	// Read CA certificate
	caCertPEM, err := os.ReadFile(caCertPath)
	if err != nil {
		return fmt.Errorf("failed to read CA certificate: %w", err)
	}

	block, _ := pem.Decode(caCertPEM)
	if block == nil {
		return fmt.Errorf("failed to parse CA certificate PEM")
	}

	caCert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return fmt.Errorf("failed to parse CA certificate: %w", err)
	}

	// Read CA private key
	caKeyPEM, err := os.ReadFile(caKeyPath)
	if err != nil {
		return fmt.Errorf("failed to read CA private key: %w", err)
	}

	block, _ = pem.Decode(caKeyPEM)
	if block == nil {
		return fmt.Errorf("failed to parse CA private key PEM")
	}

	caKey, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		// Try PKCS1 format
		caKey, err = x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return fmt.Errorf("failed to parse CA private key: %w", err)
		}
	}

	// Generate server private key
	serverPrivateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return fmt.Errorf("failed to generate server private key: %w", err)
	}

	// Create server certificate template
	serverCert := x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject: pkix.Name{
			Country:      []string{"IN"},
			Province:     []string{"GGN"},
			Locality:     []string{"Sector 48"},
			Organization: []string{"Margo"},
			CommonName:   "localhost",
		},
		NotBefore:             time.Now(),
		NotAfter:              time.Now().AddDate(1, 0, 0),
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
		DNSNames:              []string{"localhost", "127.0.0.1"},
	}

	// Create certificate signed by CA
	certBytes, err := x509.CreateCertificate(rand.Reader, &serverCert, caCert, &serverPrivateKey.PublicKey, caKey)
	if err != nil {
		return fmt.Errorf("failed to create server certificate signed by CA: %w", err)
	}

	// Write server certificate to file
	certOut, err := os.Create(serverCertFile)
	if err != nil {
		return fmt.Errorf("failed to open server cert file for writing: %w", err)
	}
	defer certOut.Close()

	if err := pem.Encode(certOut, &pem.Block{Type: "CERTIFICATE", Bytes: certBytes}); err != nil {
		return fmt.Errorf("failed to write server certificate to file: %w", err)
	}

	// Write server private key to file
	keyOut, err := os.Create(serverKeyFile)
	if err != nil {
		return fmt.Errorf("failed to open server key file for writing: %w", err)
	}
	defer keyOut.Close()

	privBytes, err := x509.MarshalPKCS8PrivateKey(serverPrivateKey)
	if err != nil {
		return fmt.Errorf("failed to marshal server private key: %w", err)
	}

	if err := pem.Encode(keyOut, &pem.Block{Type: "PRIVATE KEY", Bytes: privBytes}); err != nil {
		return fmt.Errorf("failed to write server private key to file: %w", err)
	}

	log.Printf("✓ Server certificate signed by CA: %s", serverCertFile)
	return nil
}

// ensureTLSCertificates ensures TLS certificates exist, creating them if needed
func ensureTLSCertificates() (certFile, keyFile string, err error) {
	// Define certificate paths
	certDir := "./certs"
	caCertPath := filepath.Join(certDir, "ca-cert.pem")
	caKeyPath := filepath.Join(certDir, "ca-key.pem")
	certFile = filepath.Join(certDir, "server-cert.pem")
	keyFile = filepath.Join(certDir, "server-key.pem")

	// Create certs directory if needed
	if err := os.MkdirAll(certDir, 0755); err != nil {
		return "", "", fmt.Errorf("failed to create certs directory: %w", err)
	}

	// First, copy CA files from home directory if they don't exist locally
	homeDir, err := os.UserHomeDir()
	if err == nil {
		homeCACert := filepath.Join(homeDir, "certs", "ca-cert.pem")
		homeCACKey := filepath.Join(homeDir, "certs", "ca-private.key")

		if _, err := os.Stat(caCertPath); os.IsNotExist(err) {
			if homeData, err := os.ReadFile(homeCACert); err == nil {
				if err := os.WriteFile(caCertPath, homeData, 0644); err == nil {
					log.Printf("✓ Copied CA certificate from home")
				}
			}
		}

		if _, err := os.Stat(caKeyPath); os.IsNotExist(err) {
			if homeData, err := os.ReadFile(homeCACKey); err == nil {
				if err := os.WriteFile(caKeyPath, homeData, 0600); err == nil {
					log.Printf("✓ Copied CA private key from home")
				}
			}
		}
	}

	// Check if server certificates already exist
	if _, err := os.Stat(certFile); err == nil {
		if _, err := os.Stat(keyFile); err == nil {
			log.Printf("✓ Using existing server TLS certificates")
			return certFile, keyFile, nil
		}
	}

	// Generate server certificate
	_, caKeyErr := os.Stat(caKeyPath)
	_, caCertErr := os.Stat(caCertPath)

	if caCertErr == nil && caKeyErr == nil {
		// CA files exist, use them to sign server cert
		if err := generateCASignedServerCert(caCertPath, caKeyPath, certFile, keyFile); err != nil {
			log.Printf("⚠ Failed to generate CA-signed cert (%v)", err)
			return "", "", err
		}
	} else if miafCert, miafKey := os.Getenv("MIAF_SERVER_CERT"), os.Getenv("MIAF_SERVER_KEY"); miafCert != "" && miafKey != "" {
		// No legacy CA to sign a dedicated certificate with: this port (health,
		// telemetry status) presents the WFM SVID as well.
		log.Printf("✓ Using the WFM SVID for the main port")
		return miafCert, miafKey, nil
	} else {
		log.Printf("⚠ CA files not available, server certificates should be pre-generated")
	}

	// Verify files were created
	if _, err := os.Stat(certFile); err != nil {
		return "", "", fmt.Errorf("failed to create server certificate")
	}

	return certFile, keyFile, nil
}

// ===== PERSISTENCE FUNCTIONS =====

func ensureDataDirectory() error {
	if err := os.MkdirAll("./data", 0755); err != nil {
		return fmt.Errorf("failed to create data directory: %w", err)
	}
	return nil
}

func loadClientsFromFile() error {
	if _, err := os.Stat(ClientsFile); os.IsNotExist(err) {
		log.Printf("ℹ No persisted clients found at %s (first startup)", ClientsFile)
		return nil
	}

	data, err := os.ReadFile(ClientsFile)
	if err != nil {
		return fmt.Errorf("failed to read clients file: %w", err)
	}

	mu.Lock()
	defer mu.Unlock()

	if err := json.Unmarshal(data, &clients); err != nil {
		return fmt.Errorf("failed to unmarshal clients: %w", err)
	}

	log.Printf("✓ Loaded %d clients from persistent storage", len(clients))
	for id := range clients {
		log.Printf("  - Client: %s", id)
	}
	return nil
}

func saveClientsToFile() error {
	mu.RLock()
	defer mu.RUnlock()

	log.Printf("[Persistence] Saving %d clients to disk...", len(clients))

	data, err := json.MarshalIndent(clients, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal clients: %w", err)
	}

	if err := os.WriteFile(ClientsFile, data, 0644); err != nil {
		return fmt.Errorf("failed to write clients file: %w", err)
	}

	log.Printf("[Persistence] ✅ Clients saved to %s", ClientsFile)
	return nil
}

func loadDeploymentsFromFile() error {
	if _, err := os.Stat(DeploymentsFile); os.IsNotExist(err) {
		log.Printf("ℹ No persisted deployments found at %s (first startup)", DeploymentsFile)
		return nil
	}

	data, err := os.ReadFile(DeploymentsFile)
	if err != nil {
		return fmt.Errorf("failed to read deployments file: %w", err)
	}

	mu.Lock()
	defer mu.Unlock()

	if err := json.Unmarshal(data, &deployments); err != nil {
		return fmt.Errorf("failed to unmarshal deployments: %w", err)
	}

	log.Printf("Loaded %d deployments from persistent storage", len(deployments))
	return nil
}

func saveDeploymentsToFile() error {
	mu.RLock()
	defer mu.RUnlock()

	data, err := json.MarshalIndent(deployments, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal deployments: %w", err)
	}

	if err := os.WriteFile(DeploymentsFile, data, 0644); err != nil {
		return fmt.Errorf("failed to write deployments file: %w", err)
	}

	return nil
}

// ===== MAIN =====

func main() {
	// Ensure data directory exists
	if err := ensureDataDirectory(); err != nil {
		log.Fatal(err)
	}

	// Always reset persisted data on startup — test clients from previous runs
	// are invalid (certs change each run) and only pollute the state.
	// Set KEEP_DATA=true to skip this and resume from previous state.
	if os.Getenv("KEEP_DATA") != "true" {
		log.Printf("🧹 Clearing persisted data for a clean test run (set KEEP_DATA=true to skip)")
		os.Remove(ClientsFile)
		os.Remove(DeploymentsFile)
	}

	// Load persisted data from previous runs (if not cleaned)
	if err := loadClientsFromFile(); err != nil {
		log.Printf("⚠ Failed to load clients: %v", err)
	}
	if err := loadDeploymentsFromFile(); err != nil {
		log.Printf("⚠ Failed to load deployments: %v", err)
	}
	if err := loadMIAFClients(); err != nil {
		log.Printf("⚠ Failed to load MIAF clients: %v", err)
	}

	// Load assertions from JSON (DATA-DRIVEN)
	var err error
	assertionsConfig, err = loadAssertions("manifests/assertions.json")
	if err != nil {
		log.Fatal(err)
	}

	// Setup routes
	router := mux.NewRouter()

	// Log every request with the status it was answered with, so the log alone
	// shows what a connected device sent and how the mock WFM judged it.
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rec := &statusRecorder{ResponseWriter: w, status: 200}
			next.ServeHTTP(rec, r)
			log.Printf("[Router] %s %s from %s → %d", r.Method, r.RequestURI, r.RemoteAddr, rec.status)
		})
	})
	// Record every Management Interface request for the real-device report.
	router.Use(journaled)
	router.Use(reconnectStale) // a connection made under another server certificate is closed after its request

	// Health check
	router.HandleFunc("/health", handleHealth).Methods("GET")
	// Observability health — polled by the conformance suite to verify telemetry flow.
	// Registered at both paths: bare /health/telemetry for direct access and
	// under /v1alpha2/margo so the test runner's relative endpoint /health/telemetry
	// resolves correctly when appended to the WFMServer base URL.
	router.HandleFunc("/health/telemetry", handleTelemetryHealth).Methods("GET")
	router.HandleFunc("/v1alpha2/margo/health/telemetry", handleTelemetryHealth).Methods("GET")

	// Discovery
	router.HandleFunc("/api/v1/discovery", handleDiscovery).Methods("GET")
	router.HandleFunc("/v1alpha2/margo/api/v1/discovery", handleDiscovery).Methods("GET")

	router.HandleFunc("/v1alpha2/margo/api/v1/onboarding/certificate", handleGetCertificate).Methods("GET")
	router.HandleFunc("/v1alpha2/margo/api/v1/onboarding", handleOnboarding).Methods("POST")

	// Capabilities — spec path includes {deviceId} (a device is scoped to a client, but
	// distinct from it, e.g. a gateway fronting several child devices). The no-deviceId
	// route is also kept registered for backward compatibility with existing test data.
	router.HandleFunc("/v1alpha2/margo/api/v1/clients/{clientId}/capabilities/{deviceId}", handlePostCapabilities).Methods("POST")
	router.HandleFunc("/v1alpha2/margo/api/v1/clients/{clientId}/capabilities/{deviceId}", handlePutCapabilities).Methods("PUT")
	router.HandleFunc("/v1alpha2/margo/api/v1/clients/{clientId}/capabilities", handlePostCapabilities).Methods("POST")
	router.HandleFunc("/v1alpha2/margo/api/v1/clients/{clientId}/capabilities", handlePutCapabilities).Methods("PUT")

	// Deployments
	router.HandleFunc("/v1alpha2/margo/api/v1/clients/{clientId}/deployments", handleGetDeployments).Methods("GET")
	router.HandleFunc("/v1alpha2/margo/api/v1/clients/{clientId}/bundles/{digest}", handleGetBundle).Methods("GET")
	router.HandleFunc("/v1alpha2/margo/api/v1/clients/{clientId}/deployments/{deploymentId}/{digest}", handleGetDeploymentManifest).Methods("GET")
	router.HandleFunc("/v1alpha2/margo/api/v1/clients/{clientId}/deployments/{deploymentId}/status", handlePostStatus).Methods("POST")

	// Test-control endpoint (not part of the Margo spec): lets the conformance
	// suite script an evolving desired-state timeline for reconciliation tests.
	router.HandleFunc("/v1alpha2/margo/api/v1/test/clients/{clientId}/deployments", handleTestSetDeployments).Methods("PUT")

	// Static file serving for the sample compose apps referenced by
	// sampleApps' packageLocation (not part of the Margo spec — a device-agent
	// fetches packageLocation directly, wherever it points, same as the
	// existing default template's external GitHub URL).
	router.HandleFunc("/v1alpha2/margo/sample-apps/{app}/compose.yaml", handleSampleAppFile).Methods("GET")
	router.HandleFunc("/v1alpha2/margo/ctt/probe/{deploymentId}/{service}", handleProbeReport).Methods("POST")
	router.HandleFunc("/v1alpha2/margo/ctt/problem-types/{token}", handleProblemTypeFetch) // MGMT-088: must never be requested
	registerCTTRegistry(router) // REG-002: Compose components served by the CTT itself (registry.go)

	// Ensure TLS certificates are available
	certFile, keyFile, err := ensureTLSCertificates()
	if err != nil {
		log.Fatal(err)
	}

	// OTEL observability receivers — plain HTTP so vendor device OTEL collectors
	// can push without TLS configuration. Port 4318 = OTLP HTTP, Port 9090 = Prometheus Remote Write.
	go startOTLPServer()
	go startPrometheusWriteServer()

	// MI-018 negative-test listener: the same API served over TLS with a
	// certificate NOT signed by our root CA. A device that correctly verifies
	// the WFM server certificate against the fetched root CA MUST refuse to
	// connect here. Best-effort — skipped if the untrusted cert isn't present.
	go serveUntrustedTLS(router)

	// MIAF (mTLS/SPIFFE) listener — the new-spec transport, see management_interface_server.go.
	// Opt-in via MIAF_SERVER_CERT/KEY/TRUST_CA; a no-op otherwise.
	startMIAFServer(router)

	log.Printf("🚀 Mock WFM Server starting on https://localhost%s", WFMPort)
	if err := http.ListenAndServeTLS(WFMPort, certFile, keyFile, router); err != nil {
		log.Fatal(err)
	}
}

// handleTelemetryHealth returns a JSON summary of received OTLP / Prometheus pushes.
// The conformance suite polls this to confirm the vendor's device is emitting telemetry.
func handleTelemetryHealth(w http.ResponseWriter, r *http.Request) {
	telemetryMu.RLock()
	traces := otlpTracesCount
	metrics := otlpMetricsCount
	logs := otlpLogsCount
	prom := promWriteCount
	telemetryMu.RUnlock()

	status := "idle"
	if traces > 0 || metrics > 0 || prom > 0 {
		status = "receiving"
	}
	// otlp_total: every OTLP push (traces, metrics or logs) — a device may send any of them.
	// received: the metric names and attribute keys that arrived (telemetry.go).
	respondJSON(w, 200, map[string]interface{}{"status": status, "otlp_traces": traces, "otlp_metrics": metrics, "otlp_logs": logs,
		"otlp_total": traces + metrics + logs, "prom_writes": prom, "received": telemetryInventoryNames()})
}

// startOTLPServer starts a plain HTTP server on OTLPPort that accepts OTLP
// trace/metric/log pushes from the vendor device's OTEL collector.
// The device collector should be configured with:
//   endpoint: http://<ctt-host>:4318
//   tls: { insecure: true }
func startOTLPServer() {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/traces", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if body, err := readOTLPBody(r); err == nil {
			recordOTLP(r, "traces", body)
		}
		telemetryMu.Lock()
		otlpTracesCount++
		telemetryMu.Unlock()
		log.Printf("[OTLP] trace push received (total: %d)", otlpTracesCount)
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/v1/metrics", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if body, err := readOTLPBody(r); err == nil {
			recordOTLP(r, "metrics", body)
		}
		telemetryMu.Lock()
		otlpMetricsCount++
		telemetryMu.Unlock()
		log.Printf("[OTLP] metrics push received (total: %d)", otlpMetricsCount)
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/v1/logs", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if body, err := readOTLPBody(r); err == nil {
			recordOTLP(r, "logs", body)
		}
		telemetryMu.Lock()
		otlpLogsCount++
		telemetryMu.Unlock()
		log.Printf("[OTLP] logs push received (total: %d)", otlpLogsCount)
		w.WriteHeader(http.StatusOK)
	})
	// CTT_OTLP_PORT overrides the port, e.g. when the device's own collector
	// already holds 4318 on the same host.
	port := OTLPPort
	if p := strings.TrimSpace(os.Getenv("CTT_OTLP_PORT")); p != "" {
		port = ":" + strings.TrimPrefix(p, ":")
	}
	log.Printf("📡 OTLP HTTP receiver on http://0.0.0.0%s (traces /v1/traces, metrics /v1/metrics, logs /v1/logs)", port)
	if err := http.ListenAndServe(port, mux); err != nil {
		log.Printf("[OTLP] server stopped: %v", err)
	}
}

// startPrometheusWriteServer starts a plain HTTP server on PromWritePort that
// accepts Prometheus Remote Write pushes from the vendor device's OTEL collector.
// The device collector should be configured with:
//   endpoint: http://<ctt-host>:9090/api/v1/write
func startPrometheusWriteServer() {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/write", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		io.Copy(io.Discard, r.Body)
		telemetryMu.Lock()
		promWriteCount++
		telemetryMu.Unlock()
		log.Printf("[Prometheus] remote write received (total: %d)", promWriteCount)
		w.WriteHeader(http.StatusNoContent)
	})
	log.Printf("📊 Prometheus Remote Write receiver on http://0.0.0.0%s/api/v1/write", PromWritePort)
	if err := http.ListenAndServe(PromWritePort, mux); err != nil {
		log.Printf("[Prometheus] server stopped: %v", err)
	}
}

// UntrustedTLSPort serves the API with a non-CA-signed cert for the MI-018
// negative test. Not part of the Margo spec.
const UntrustedTLSPort = ":3002"

func serveUntrustedTLS(router http.Handler) {
	cert := filepath.Join("utils", "certs", "untrusted-server-cert.pem")
	key := filepath.Join("utils", "certs", "untrusted-server-key.pem")
	if _, err := os.Stat(cert); err != nil {
		log.Printf("[MI-018] untrusted-CA listener disabled (%s not found)", cert)
		return
	}
	log.Printf("🔒 untrusted-CA listener on https://localhost%s (MI-018 negative test)", UntrustedTLSPort)
	if err := http.ListenAndServeTLS(UntrustedTLSPort, cert, key, router); err != nil {
		log.Printf("[MI-018] untrusted-CA listener stopped: %v", err)
	}
}
