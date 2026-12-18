package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"archive/tar"
	"compress/gzip"
	"errors"
	"gopkg.in/yaml.v3"
	"io"
)

// Rule defines the configurable constraints and report metadata for validating an application description field.
type Rule struct {
	Type         string            `json:"type"`
	Required     bool              `json:"required"`
	Enum         []string          `json:"enum,omitempty"`
	Regex        string            `json:"regex,omitempty"`
	Reference    string            `json:"reference,omitempty"`
	RequiredWhen map[string]string `json:"requiredWhen,omitempty"`
	MinItems     int               `json:"minItems,omitempty"`
	Parent       string            `json:"parent,omitempty"`

	DisplayName string `json:"displayName,omitempty"`
	Expected    string `json:"expected,omitempty"`
}

const (
	// Configuration files
	appDescriptionSpecFile = "application-description-spec.json"
	validationMessagesFile = "validation-messages.yaml"

	// Deployment types
	deploymentTypeHelm   = "helm"
	deploymentTypeCustom = "custom"

	// Deployment fields
	fieldDeploymentProfiles   = "deploymentProfiles"
	fieldComponents           = "components"
	fieldProperties           = "properties"
	fieldRepository           = "repository"
	fieldRevision             = "revision"
	fieldDeviceConstraints    = "deviceConstraints"
	fieldEligibilityRules     = "eligibilityRules"
	fieldCapacityRequirements = "capacityRequirements"

	// Selector fields
	fieldPropertySelector = "propertySelector"
	fieldLabelSelector    = "labelSelector"
	fieldMatchExpressions = "matchExpressions"
	fieldItemSelector     = "itemSelector"
	fieldValues           = "values"
	fieldOperator         = "operator"
	fieldKey              = "key"

	// Selector operators
	operatorIn           = "In"
	operatorNotIn        = "NotIn"
	operatorExists       = "Exists"
	operatorDoesNotExist = "DoesNotExist"
	operatorGt           = "Gt"
	operatorLt           = "Lt"
	operatorContainsAll  = "ContainsAll"
	operatorContainsAny  = "ContainsAny"

	// Data types
	dataTypeString  = "string"
	dataTypeBoolean = "boolean"
	dataTypeInteger = "integer"
	dataTypeDouble  = "double"
	dataTypeNumber  = "number"
	dataTypeObject  = "object"

	// Capacity
	capacityCPU     = "cpu"
	capacityMemory  = "memory"
	capacityStorage = "storage"

	// Report statuses
	statusPass   = "PASS"
	statusFail   = "FAIL"
	statusWarn   = "WARN"
	statusInfo   = "INFO"
	statusNA     = "N/A"
	statusNotRun = "NOT RUN"

	// Helm
	helmChartFile       = "Chart.yaml"
	helmChartAPIVersion = "v2"
	helmHookAnnotation  = "helm.sh/hook"
	helmTemplatesDir    = "/templates/"
	helmCRDsDir         = "crds"
	helmSubchartsDir    = "charts"

	// OCI
	ociManifestMinLayers = 1

	// Archive
	maxSubchartFileSize = 32 << 20

	// Extensions
	extensionPrefix = "x-"

	// Application Description CR-IDs
	crAppDesc015 = "MARGO-APP-APPDESC-015"
	crAppDesc016 = "MARGO-APP-APPDESC-016"
	crAppDesc017 = "MARGO-APP-APPDESC-017"
	crAppDesc044 = "MARGO-APP-APPDESC-044"
	crAppDesc045 = "MARGO-APP-APPDESC-045"
	crAppDesc038 = "MARGO-APP-APPDESC-038"
	crAppDesc046 = "MARGO-APP-APPDESC-046"
	crAppDesc047 = "MARGO-APP-APPDESC-047"
	crAppDesc050 = "MARGO-APP-APPDESC-050"
	crAppDesc051 = "MARGO-APP-APPDESC-051"
	crAppDesc052 = "MARGO-APP-APPDESC-052"
	crAppDesc054 = "MARGO-APP-APPDESC-054"
	crAppDesc056 = "MARGO-APP-APPDESC-056"
	crAppDesc057 = "MARGO-APP-APPDESC-057"
	crAppDesc059 = "MARGO-APP-APPDESC-059"

	// Device requirements
	crDeviceReq001 = "CAND-APP-DEVREQ-001"
	// Extensibility requirements
	crExt001 = "MARGO-APP-EXT-001"
	crExt007 = "MARGO-APP-EXT-007"

	// Optional naming permissions
	crAppDesc055 = "MARGO-APP-APPDESC-055"
	crAppDesc058 = "MARGO-APP-APPDESC-058"
)

// ValidateAppDescription validates the application description against configured rules and messages
func ValidateAppDescription(
	app *ApplicationDescription,
	raw map[string]any,
	report *ValidationReport,
) error {
	rules := LoadRules()

	messages, err := LoadMessages(validationMessagesFile)
	if err != nil {
		return err
	}

	references := BuildReferences(raw)

	// Sorted, so that the report lists the rows in the same order every run.
	paths := make([]string, 0, len(rules))
	for path := range rules {
		paths = append(paths, path)
	}
	sort.Strings(paths)

	for _, path := range paths {
		rule := rules[path]
		values := GetValues(raw, path)

		validateRule(
			report,
			path,
			values,
			rule,
			references,
			messages,
			raw,
		)
	}

	ValidateMatchExpressions(raw, report, messages)
	ValidateRevisionPlus(raw, report, messages)
	ValidateExtensions(raw, report, messages)
	ValidateSchemaOptionsDataType(raw, report, messages)
	ValidateDescriptionFile(raw, report, messages)
	ValidateLicenseFile(raw, report, messages)
	ValidateReleaseNotesFile(raw, report, messages)
	ValidateSelectSchemaOptions(raw, report, messages)

	ValidateCustomProfiles(app, report)
	ValidateExtensionPlacement(raw, report)
	ValidateConfigurationParts(raw, report)
	ValidateCustomProfileEligibilityRules(raw, report)
	ValidateHelmComponents(app, report)

	ValidatePropertySelectors(raw, report)
	ValidateLabelSelectors(raw, report)
	ValidateCapacityConstraints(raw, report)
	ValidateOptionalAppDescriptionFeatures(raw, report)
	ValidateExtensionOptionalNames(raw, report)
	ValidateOptionalNameDashes(raw, report)
	ValidateRequirementRows(raw, report)

	return nil
}

var capabilityTypes = map[string]string{
	"id":                       "string",
	"vendor":                   "string",
	"modelNumber":              "string",
	"serialNumber":             "string",
	"memory":                   "string",
	"storage":                  "string",
	"otelCollector":            "boolean",
	"supportedRuntimes":        "array[string]",
	"supportedDeploymentTypes": "array[string]",
	"cpus":                     "array[object]",
	"peripherals":              "array[object]",
	"interfaces":               "array[object]",
}

var capabilityFields = map[string]map[string]string{
	"cpus": {
		"cores":        "number",
		"architecture": "string",
	},
	"peripherals": {
		"type":         "string",
		"manufacturer": "string",
		"model":        "string",
	},
	"interfaces": {
		"type": "string",
	},
}

// isArrayIndex reports whether a JSON Pointer token is an array index
// (RFC 6901: "0" or digits without a leading zero).
func isArrayIndex(token string) bool {
	if token == "" || (len(token) > 1 && token[0] == '0') {
		return false
	}

	for _, r := range token {
		if r < '0' || r > '9' {
			return false
		}
	}

	return true
}

func resolveCapabilityType(pointer string) (string, string) {
	if pointer == "" {
		return dataTypeObject, "known"
	}

	if !strings.HasPrefix(pointer, "/") {
		return "", "invalid"
	}

	parts := strings.Split(pointer[1:], "/")

	for index, part := range parts {
		part = strings.ReplaceAll(part, "~1", "/")
		part = strings.ReplaceAll(part, "~0", "~")
		parts[index] = part
	}

	kind, exists := capabilityTypes[parts[0]]
	if !exists {
		return "", "unknown"
	}

	if len(parts) == 1 {
		return kind, "known"
	}

	// Below the top level the pointer must index an array entry.
	if !isArrayIndex(parts[1]) {
		return "", "invalid"
	}

	// One entry of a string array (e.g. /supportedRuntimes/0) is a string.
	if kind == "array[string]" {
		if len(parts) == 2 {
			return dataTypeString, "known"
		}
		return "", "invalid"
	}

	fields, hasFields := capabilityFields[parts[0]]
	if !hasFields {
		return "", "invalid"
	}

	if len(parts) == 2 {
		return dataTypeObject, "known"
	}

	if len(parts) == 3 {
		fieldType, exists := fields[parts[2]]
		if exists {
			return fieldType, "known"
		}

		// The rc.3 schema allows other fields in these entries; they match
		// only if the device reports them.
		return "", "unknown"
	}

	return "", "invalid"
}

func ValidatePropertySelectors(
	raw map[string]any,
	report *ValidationReport,
) {
	profiles, _ := raw[fieldDeploymentProfiles].([]any)

	for profileIndex, profileRaw := range profiles {
		profile, ok := profileRaw.(map[string]any)
		if !ok {
			continue
		}

		constraints, _ := profile[fieldDeviceConstraints].(map[string]any)
		rules, _ := constraints[fieldEligibilityRules].([]any)

		for ruleIndex, ruleRaw := range rules {
			rule, ok := ruleRaw.(map[string]any)
			if !ok {
				continue
			}

			selector, ok := rule[fieldPropertySelector].(map[string]any)
			if !ok {
				continue
			}

			expressions, _ := selector[fieldMatchExpressions].([]any)

			for exprIndex, exprRaw := range expressions {
				expr, ok := exprRaw.(map[string]any)
				if !ok {
					continue
				}

				key, _ := expr[fieldKey].(string)

				field := fmt.Sprintf(
					"deploymentProfiles[%d].eligibilityRules[%d].propertySelector.matchExpressions[%d]",
					profileIndex,
					ruleIndex,
					exprIndex,
				)

				report.Check(
					crAppDesc015,
					field,
					"capability property",
					"Supported rc.3 capability type",
				)

				kind, status := resolveCapabilityType(key)

				switch {
				case status == "unknown":
					report.Mark(
						statusWarn,
						key,
						"Unknown rc.3 capability property; it matches only if the device reports it.",
					)

				case status == "invalid" || kind == dataTypeObject:
					report.Fail(
						key,
						"Property selector does not resolve to a supported capability value.",
					)

				// The operator on an array of objects is judged by
				// CAND-APP-APPDESC-009 (requirement_rows.go).

				default:
					report.Pass(
						key,
						"Property selector resolves to "+kind+".",
					)
				}
			}
		}
	}
}

func typeClass(v any) string {

	switch v.(type) {

	case int, int64, float64:
		return "number"

	case string:
		return "string"

	case bool:
		return "boolean"

	default:
		return "unknown"
	}
}

// LoadMessages loads validation messages and CR-ID mappings from the YAML configuration file.
func LoadMessages(
	file string,
) (
	map[string]ValidationMessage,
	error,
) {
	messages := make(map[string]ValidationMessage)

	data, err := os.ReadFile(file)

	if err != nil {
		return nil, err
	}

	err = yaml.Unmarshal(
		data,
		&messages,
	)

	if err != nil {
		return nil, err
	}

	return messages, nil
}

func GetValues(
	raw map[string]any,
	path string,
) []any {

	return walk(
		raw,
		strings.Split(
			path,
			".",
		),
	)
}

// LoadRules loads application description validation rules from JSON.
func LoadRules() map[string]Rule {
	rules := make(map[string]Rule)

	data, err := os.ReadFile(appDescriptionSpecFile)
	if err != nil {
		panic(err)
	}

	if err := json.Unmarshal(data, &rules); err != nil {
		panic(err)
	}

	return rules
}

// formatActual converts a validation value into a readable format for the validation report.
func formatActual(
	value any,
) string {

	switch v := value.(type) {

	case map[string]any:

		return fmt.Sprintf(
			"%d properties",
			len(v),
		)

	case []any:

		return fmt.Sprintf(
			"%d item(s)",
			len(v),
		)

	default:

		return fmt.Sprintf(
			"%v",
			v,
		)
	}
}

// BuildReferences builds lookup sets used to validate references between application description fields.
func BuildReferences(
	raw map[string]any,
) map[string]map[string]bool {

	refs := map[string]map[string]bool{
		"parameters":                         {},
		"configuration.schema":               {},
		"deploymentProfiles.components.name": {},
	}

	// parameters
	if parameters, ok :=
		raw["parameters"].(map[string]any); ok {

		for name := range parameters {

			refs["parameters"][name] = true
		}
	}

	// configuration.schema.name
	schemaNames := GetValues(
		raw,
		"configuration.schema.name",
	)

	for _, value := range schemaNames {

		refs["configuration.schema"][fmt.Sprintf(
			"%v",
			value,
		)] = true
	}

	// deploymentProfiles.components.name
	componentNames := GetValues(
		raw,
		"deploymentProfiles.components.name",
	)

	for _, value := range componentNames {

		refs["deploymentProfiles.components.name"][fmt.Sprintf(
			"%v",
			value,
		)] = true
	}

	return refs
}

// walk recursively traverses maps and slices to resolve values for a dot-separated field path.
func walk(
	current any,
	parts []string,
) []any {

	if len(parts) == 0 {

		return []any{
			current,
		}
	}

	switch value := current.(type) {

	case map[string]any:

		if next, ok := value[parts[0]]; ok {

			return walk(
				next,
				parts[1:],
			)
		}

		results := make([]any, 0)

		for _, item := range value {

			results = append(
				results,
				walk(
					item,
					parts,
				)...,
			)
		}

		return results

	case []any:

		results := make([]any, 0)

		for _, item := range value {

			results = append(
				results,
				walk(
					item,
					parts,
				)...,
			)
		}

		return results
	}

	return nil
}

// validateValue validates a single field value against enum, regex, and reference constraints.
func validateRule(
	report *ValidationReport,
	field string,
	values []any,
	rule Rule,
	refs map[string]map[string]bool,
	messages map[string]ValidationMessage,
	raw map[string]any,
) {
	msg, ok := messages[field]

	if !ok {
		msg = ValidationMessage{
			Check: CheckMessage{
				Datatype: rule.Type,
				Expected: buildExpected(rule),
			},
		}
	}

	if msg.Check.Datatype == "" {
		msg.Check.Datatype = rule.Type
	}

	if msg.Check.Expected == "" {
		msg.Check.Expected = buildExpected(rule)
	}

	expected := msg.Check.Expected

	if rule.Expected != "" {
		expected = rule.Expected
	}

	if rule.Parent != "" &&
		len(GetValues(raw, rule.Parent)) == 0 {
		return
	}

	if rule.Required && len(values) == 0 {
		displayField := field

		if rule.DisplayName != "" {
			displayField = rule.DisplayName
		}

		check(
			report,
			msg.CRID,
			displayField,
			msg.Check.Datatype,
			expected,
		)

		fail(
			report,
			"(missing)",
			msg.Fail.Missing,
		)
		return
	}

	for _, value := range values {
		displayField := field

		if rule.DisplayName != "" {
			displayField = rule.DisplayName
		}

		if len(values) > 1 {
			displayField = fmt.Sprintf(
				"%s (%v)",
				displayField,
				value,
			)
		}

		check(
			report,
			msg.CRID,
			displayField,
			msg.Check.Datatype,
			expected,
		)

		validateValue(
			report,
			field,
			value,
			rule,
			refs,
			messages,
		)
	}
}

// validateValue validates a single field value against enum, regex, and reference constraints.
func validateValue(
	report *ValidationReport,
	field string,
	value any,
	rule Rule,
	refs map[string]map[string]bool,
	messages map[string]ValidationMessage,
) {
	msg := messages[field]
	actual := formatActual(value)

	if rule.MinItems > 0 {
		items, ok := value.([]any)

		if !ok || len(items) < rule.MinItems {
			failInvalid(report, actual, msg)
			return
		}
	}

	if len(rule.Enum) > 0 {
		valid := false

		for _, enumValue := range rule.Enum {
			if enumValue == actual {
				valid = true
				break
			}
		}

		if !valid {
			failInvalid(report, actual, msg)
			return
		}
	}

	if rule.Regex != "" {
		re := regexp.MustCompile(rule.Regex)

		if !re.MatchString(actual) {
			failInvalid(report, actual, msg)
			return
		}
	}

	if rule.Reference != "" {
		refMap := refs[rule.Reference]

		if items, ok := value.([]any); ok {
			for _, item := range items {
				if badActual, invalid := firstUnreferencedItem(
					item,
					refMap,
				); invalid {
					failInvalid(report, badActual, msg)
					return
				}
			}
		} else if !refMap[actual] {
			failInvalid(report, actual, msg)
			return
		}
	}

	pass(
		report,
		actual,
		msg.Pass.Description,
	)
}

func firstUnreferencedItem(item any, refMap map[string]bool) (string, bool) {

	nested, isNested := item.([]any)
	if !isNested {

		actual := formatActual(item)
		if !refMap[actual] {
			return actual, true
		}
		return "", false
	}

	for _, nestedItem := range nested {

		actual := formatActual(nestedItem)
		if !refMap[actual] {
			return actual, true
		}
	}

	return "", false
}

// buildExpected returns the expected validation value or derives it from the configured rule.
func buildExpected(
	rule Rule,
) string {

	if rule.Expected != "" {

		return rule.Expected
	}

	if len(rule.Enum) > 0 {

		return strings.Join(
			rule.Enum,
			", ",
		)
	}

	if rule.Regex != "" {

		return rule.Regex
	}

	if rule.Reference != "" {

		return "reference -> " +
			rule.Reference
	}

	if rule.Required {

		return "Required (non-empty)"
	}

	return ""
}

// check adds a validation check with its CR-ID, field, type, and expected value to the report.
func check(
	report *ValidationReport,
	crId string,
	field string,
	dataType string,
	expected string,
) {

	fmt.Println(
		"Validate",
		field,
		"CRID:",
		crId,
	)

	report.Check(
		crId,
		field,
		dataType,
		expected,
	)
}

// pass marks the current validation check as passed and records the actual value and details.
func pass(
	report *ValidationReport,
	actual string,
	details string,
) {

	fmt.Println("PASS", details)

	report.Pass(
		actual,
		details,
	)
}

// fail marks the current validation check as failed and records the actual value and failure details.
func fail(
	report *ValidationReport,
	actual string,
	details string,
) {

	fmt.Println("FAIL", details)

	report.Fail(
		actual,
		details,
	)
}

// failInvalid reports a validation failure when a value does not satisfy the configured rule.
func failInvalid(
	report *ValidationReport,
	actual string,
	msg ValidationMessage,
) {

	fail(
		report,
		actual,
		msg.Fail.Invalid,
	)
}

func ValidateMatchExpressions(
	raw map[string]any,
	report *ValidationReport,
	messages map[string]ValidationMessage,
) {

	expressionLists := GetValues(
		raw,
		"matchExpressions",
	)

	for _, expressionList := range expressionLists {

		expressions, ok := expressionList.([]any)
		if !ok {
			continue
		}

		validateExpressionList(
			expressions,
			report,
			messages,
		)
	}
}
func validateInOperator(
	expr map[string]any,
	report *ValidationReport,
	messages map[string]ValidationMessage,
) {
	msg020 := messages["matchExpressions.in-notin.values"]

	check(
		report,
		msg020.CRID,
		"matchExpressions.in-notin.values",
		msg020.Check.Datatype,
		msg020.Check.Expected,
	)

	values, ok := expr[fieldValues]
	if !ok {
		fail(
			report,
			"(missing)",
			msg020.Fail.Missing,
		)
		return
	}

	pass(
		report,
		"present",
		msg020.Pass.Description,
	)

	arr, ok := values.([]any)
	if !ok || len(arr) == 0 {
		return
	}

	msg021 := messages["matchExpressions.in-notin.validType"]

	check(
		report,
		msg021.CRID,
		"matchExpressions.in-notin.validType",
		msg021.Check.Datatype,
		msg021.Check.Expected,
	)

	boolCount := 0

	for _, value := range arr {
		switch value.(type) {
		case bool:
			boolCount++

		case string, int, int64, float64:

		default:
			fail(
				report,
				fmt.Sprintf("%v", value),
				msg021.Fail.Invalid,
			)
			return
		}
	}

	if boolCount > 0 && len(arr) != 1 {
		fail(
			report,
			fmt.Sprintf("%v", arr),
			msg021.Fail.Invalid,
		)
		return
	}

	pass(
		report,
		formatActual(arr),
		msg021.Pass.Description,
	)

	msg022 := messages["matchExpressions.in-notin.sameType"]

	check(
		report,
		msg022.CRID,
		"matchExpressions.in-notin.sameType",
		msg022.Check.Datatype,
		msg022.Check.Expected,
	)

	firstType := typeClass(arr[0])

	for _, value := range arr[1:] {
		if typeClass(value) != firstType {
			fail(
				report,
				fmt.Sprintf("%v", arr),
				msg022.Fail.Invalid,
			)
			return
		}
	}

	pass(
		report,
		firstType,
		msg022.Pass.Description,
	)
}
func validateExistsOperator(
	expr map[string]any,
	report *ValidationReport,
	messages map[string]ValidationMessage,
) {
	msg := messages["matchExpressions.exists.values"]

	check(
		report,
		msg.CRID,
		"matchExpressions.exists.values",
		msg.Check.Datatype,
		msg.Check.Expected,
	)

	if _, exists := expr[fieldValues]; exists {
		fail(
			report,
			"values present",
			msg.Fail.Invalid,
		)
		return
	}

	pass(
		report,
		"(omitted)",
		msg.Pass.Description,
	)
}

func validateGtLtOperator(
	expr map[string]any,
	report *ValidationReport,
	messages map[string]ValidationMessage,
) {
	msg024 := messages["matchExpressions.gtlt.values"]

	check(
		report,
		msg024.CRID,
		"matchExpressions.gtlt.values",
		msg024.Check.Datatype,
		msg024.Check.Expected,
	)

	values, ok := expr[fieldValues]
	if !ok {
		fail(
			report,
			"(missing)",
			msg024.Fail.Missing,
		)
		return
	}

	pass(
		report,
		"present",
		msg024.Pass.Description,
	)

	msg026 := messages["matchExpressions.gtlt.singleValue"]

	check(
		report,
		msg026.CRID,
		"matchExpressions.gtlt.singleValue",
		msg026.Check.Datatype,
		msg026.Check.Expected,
	)

	arr, ok := values.([]any)
	if !ok || len(arr) != 1 {
		fail(
			report,
			fmt.Sprintf("%v", values),
			msg026.Fail.Invalid,
		)
		return
	}

	pass(
		report,
		fmt.Sprintf("%v", arr[0]),
		msg026.Pass.Description,
	)

	msg025 := messages["matchExpressions.gtlt.numeric"]

	check(
		report,
		msg025.CRID,
		"matchExpressions.gtlt.numeric",
		msg025.Check.Datatype,
		msg025.Check.Expected,
	)

	switch value := arr[0].(type) {
	case int, int64, float64:
		pass(
			report,
			fmt.Sprintf("%v", value),
			msg025.Pass.Description,
		)

	case string:
		if _, err := strconv.ParseFloat(value, 64); err != nil {
			fail(
				report,
				value,
				msg025.Fail.Invalid,
			)
			return
		}

		pass(
			report,
			value,
			msg025.Pass.Description,
		)

	default:
		fail(
			report,
			fmt.Sprintf("%v", arr[0]),
			msg025.Fail.Invalid,
		)
	}
}
func validateContainsOperator(
	expr map[string]any,
	report *ValidationReport,
	messages map[string]ValidationMessage,
) {
	msg027 := messages["matchExpressions.contains.itemSelector"]

	check(
		report,
		msg027.CRID,
		"matchExpressions.contains.itemSelector",
		msg027.Check.Datatype,
		msg027.Check.Expected,
	)

	if _, exists := expr[fieldItemSelector]; !exists {
		fail(
			report,
			"(missing)",
			msg027.Fail.Missing,
		)
	} else {
		pass(
			report,
			"present",
			msg027.Pass.Description,
		)
	}

	msg028 := messages["matchExpressions.contains.matchExpressions"]

	check(
		report,
		msg028.CRID,
		"matchExpressions.contains.matchExpressions",
		msg028.Check.Datatype,
		msg028.Check.Expected,
	)

	itemSelector, ok := expr[fieldItemSelector].(map[string]any)

	if !ok {
		fail(
			report,
			"(missing)",
			msg028.Fail.Missing,
		)
	} else {
		matchExpressions, ok := itemSelector[fieldMatchExpressions].([]any)

		if !ok {
			fail(
				report,
				"(missing)",
				msg028.Fail.Missing,
			)
		} else if len(matchExpressions) == 0 {
			fail(
				report,
				"0 expressions",
				msg028.Fail.Missing,
			)
		} else {
			pass(
				report,
				fmt.Sprintf("%d item(s)", len(matchExpressions)),
				msg028.Pass.Description,
			)

			validateExpressionList(
				matchExpressions,
				report,
				messages,
			)
		}
	}

	msg029 := messages["matchExpressions.contains.values"]

	check(
		report,
		msg029.CRID,
		"matchExpressions.contains.values",
		msg029.Check.Datatype,
		msg029.Check.Expected,
	)

	if _, exists := expr[fieldValues]; exists {
		fail(
			report,
			"values present",
			msg029.Fail.Invalid,
		)
		return
	}

	pass(
		report,
		"(omitted)",
		msg029.Pass.Description,
	)
}

func runCustomCheck(
	report *ValidationReport,
	msg ValidationMessage,
	actual string,
	success bool,
) {

	check(
		report,
		msg.CRID,
		"",
		msg.Check.Datatype,
		msg.Check.Expected,
	)

	if success {

		pass(
			report,
			actual,
			msg.Pass.Description,
		)

		return
	}

	fail(
		report,
		actual,
		msg.Fail.Invalid,
	)
}
func ValidateRevisionPlus(
	raw map[string]any,
	report *ValidationReport,
	messages map[string]ValidationMessage,
) {
	msg := messages["deploymentProfiles.components.properties.revisionPlus"]

	revisions := GetValues(
		raw,
		"deploymentProfiles.components.properties.revision",
	)

	for _, revisionRaw := range revisions {
		revision := fmt.Sprintf("%v", revisionRaw)

		check(
			report,
			msg.CRID,
			"revision (+)",
			msg.Check.Datatype,
			msg.Check.Expected,
		)

		if strings.Contains(revision, "+") {
			fail(
				report,
				revision,
				msg.Fail.Invalid,
			)
		} else {
			pass(
				report,
				revision,
				msg.Pass.Description,
			)
		}
	}
}

func validateExpressionList(
	expressions []any,
	report *ValidationReport,
	messages map[string]ValidationMessage,
) {
	for _, expression := range expressions {
		expr, ok := expression.(map[string]any)
		if !ok {
			continue
		}

		operator, _ := expr[fieldOperator].(string)

		switch operator {
		case operatorIn, operatorNotIn:
			validateInOperator(expr, report, messages)

		case operatorExists, operatorDoesNotExist:
			validateExistsOperator(expr, report, messages)

		case operatorGt, operatorLt:
			validateGtLtOperator(expr, report, messages)

		case operatorContainsAll, operatorContainsAny:
			validateContainsOperator(expr, report, messages)
		}
	}
}

func ValidateExtensions(
	raw map[string]any,
	report *ValidationReport,
	messages map[string]ValidationMessage,
) {
	var walkExtensions func(any)

	walkExtensions = func(node any) {
		if list, ok := node.([]any); ok {
			for _, child := range list {
				walkExtensions(child)
			}
			return
		}

		fields, ok := node.(map[string]any)
		if !ok {
			return
		}

		for key, value := range fields {
			if strings.HasPrefix(key, extensionPrefix) {
				validateExtensionName(report, key)

				msgValue := messages["extensions.value"]

				check(
					report,
					msgValue.CRID,
					key,
					msgValue.Check.Datatype,
					msgValue.Check.Expected,
				)

				if _, ok := value.(map[string]any); !ok {
					fail(
						report,
						fmt.Sprintf("%T", value),
						msgValue.Fail.Invalid,
					)
				} else {
					pass(
						report,
						dataTypeObject,
						msgValue.Pass.Description,
					)
				}

				// Extension content is free-form.
				// Do not recurse into extension values.
				continue
			}

			walkExtensions(value)
		}
	}

	walkExtensions(raw)
}

func ValidateSchemaOptionsDataType(
	raw map[string]any,
	report *ValidationReport,
	messages map[string]ValidationMessage,
) {
	msg := messages["configuration.schema.options.datatype"]

	schemas := configurationSchemas(raw)

	for _, schemaRaw := range schemas {
		schema, ok := schemaRaw.(map[string]any)
		if !ok {
			continue
		}

		dataType, _ := schema["dataType"].(string)
		options, ok := schema["options"].([]any)
		if !ok {
			continue
		}

		check(
			report,
			msg.CRID,
			"configuration.schema.options",
			msg.Check.Datatype,
			msg.Check.Expected,
		)

		valid := true

		for _, option := range options {
			switch dataType {
			case dataTypeString:
				_, valid = option.(string)

			case dataTypeBoolean:
				_, valid = option.(bool)

			case dataTypeInteger:
				switch value := option.(type) {
				case int:
					valid = true

				case float64:
					valid = value == float64(int(value))

				default:
					valid = false
				}

			case dataTypeDouble:
				switch option.(type) {
				case int, float64:
					valid = true

				default:
					valid = false
				}
			}

			if !valid {
				fail(
					report,
					fmt.Sprintf("%v", option),
					msg.Fail.Invalid,
				)
				break
			}
		}

		if valid {
			pass(
				report,
				"datatype match",
				msg.Pass.Description,
			)
		}
	}
}

func ValidateDescriptionFile(
	raw map[string]any,
	report *ValidationReport,
	messages map[string]ValidationMessage,
) {
	msg := messages["metadata.catalog.application.descriptionFile"]

	files := GetValues(
		raw,
		"metadata.catalog.application.descriptionFile",
	)

	if len(files) == 0 {
		return
	}

	for _, file := range files {
		name := fmt.Sprintf("%v", file)

		check(
			report,
			msg.CRID,
			"descriptionFile",
			msg.Check.Datatype,
			msg.Check.Expected,
		)

		lower := strings.ToLower(name)

		if strings.HasSuffix(lower, ".md") ||
			strings.HasSuffix(lower, ".markdown") {
			pass(report, name, msg.Pass.Description)
		} else {
			fail(report, name, msg.Fail.Invalid)
		}
	}
}
func ValidateLicenseFile(
	raw map[string]any,
	report *ValidationReport,
	messages map[string]ValidationMessage,
) {
	msg := messages["metadata.catalog.application.licenseFile"]

	files := GetValues(
		raw,
		"metadata.catalog.application.licenseFile",
	)

	for _, file := range files {
		name := strings.ToLower(fmt.Sprintf("%v", file))

		check(
			report,
			msg.CRID,
			"licenseFile",
			msg.Check.Datatype,
			msg.Check.Expected,
		)

		if strings.HasSuffix(name, ".txt") ||
			strings.HasSuffix(name, ".md") ||
			strings.HasSuffix(name, ".markdown") ||
			strings.HasSuffix(name, ".pdf") {
			pass(report, name, msg.Pass.Description)
		} else {
			fail(report, name, msg.Fail.Invalid)
		}
	}
}

func ValidateReleaseNotesFile(
	raw map[string]any,
	report *ValidationReport,
	messages map[string]ValidationMessage,
) {
	msg := messages["metadata.catalog.application.releaseNotes"]

	files := GetValues(
		raw,
		"metadata.catalog.application.releaseNotes",
	)

	for _, file := range files {
		name := strings.ToLower(fmt.Sprintf("%v", file))

		check(
			report,
			msg.CRID,
			"releaseNotes",
			msg.Check.Datatype,
			msg.Check.Expected,
		)

		if strings.HasSuffix(name, ".md") ||
			strings.HasSuffix(name, ".markdown") ||
			strings.HasSuffix(name, ".pdf") {
			pass(report, name, msg.Pass.Description)
		} else {
			fail(report, name, msg.Fail.Invalid)
		}
	}
}

// configurationSchemas returns every entry of configuration.schema.
// GetValues returns the schema list as one value, so it is flattened here.
func configurationSchemas(raw map[string]any) []any {
	var schemas []any

	for _, value := range GetValues(raw, "configuration.schema") {
		if list, ok := value.([]any); ok {
			schemas = append(schemas, list...)
			continue
		}

		schemas = append(schemas, value)
	}

	return schemas
}

func ValidateSelectSchemaOptions(
	raw map[string]any,
	report *ValidationReport,
	messages map[string]ValidationMessage,
) {
	msg := messages["configuration.schema.options"]

	schemas := configurationSchemas(raw)

	for _, schemaRaw := range schemas {
		schema, ok := schemaRaw.(map[string]any)
		if !ok {
			continue
		}

		_, hasOptions := schema["options"]
		_, hasMultiselect := schema["multiselect"]

		if !hasOptions && !hasMultiselect {
			continue
		}

		check(
			report,
			msg.CRID,
			"configuration.schema.options",
			msg.Check.Datatype,
			msg.Check.Expected,
		)

		options, ok := schema["options"].([]any)
		if !ok || len(options) == 0 {
			fail(
				report,
				"(missing)",
				msg.Fail.Missing,
			)
			continue
		}

		pass(
			report,
			fmt.Sprintf("%d option(s)", len(options)),
			msg.Pass.Description,
		)
	}
}

func ValidateCustomProfiles(
	app *ApplicationDescription,
	report *ValidationReport,
) {
	for _, profile := range app.DeploymentProfile {

		if profile.Type != deploymentTypeCustom {
			continue
		}

		for _, component := range profile.Components {
			validateCustomComponent(component, report)

			// MARGO-APP-EXT-001 states the same requirement as APPDESC-045.
			report.RepeatLast(crExt001)
		}
	}
}

// validateCustomComponent checks that the workload artifact of one component
// of a custom deployment profile is packaged in OCI blobs (MARGO-APP-APPDESC-045).
func validateCustomComponent(
	component Component,
	report *ValidationReport,
) {

	report.Check(
		crAppDesc045,
		fmt.Sprintf(
			"Custom component '%s'",
			component.Name,
		),
		"custom deployment",
		"OCI artifact manifest with at least one retrievable blob",
	)

	if err := ValidateOCIComponent(component); err != nil {
		report.Fail(
			component.Name,
			err.Error(),
		)
		return
	}

	repository, _ := component.Properties[fieldRepository].(string)
	revision, _ := component.Properties[fieldRevision].(string)

	reference := strings.TrimPrefix(
		repository,
		schemeOCI,
	) + ":" + revision

	repo, err := newRepository(reference)
	if err != nil {
		report.Fail(
			component.Name,
			err.Error(),
		)
		return
	}

	body, err := fetchManifest(repo)
	if err != nil {
		report.Fail(
			component.Name,
			err.Error(),
		)
		return
	}

	var manifest Manifest

	if err := json.Unmarshal(body, &manifest); err != nil {
		report.Fail(
			component.Name,
			"Invalid OCI manifest: "+err.Error(),
		)
		return
	}

	if len(manifest.Layers) == 0 {
		report.Fail(
			component.Name+": 0 OCI layers",
			"Custom deployment workload artifacts MUST be packaged in an OCI blob.",
		)
		return
	}

	var problems []string

	for _, layer := range manifest.Layers {

		blob, err := fetchBlob(repo, layer)

		if err != nil {
			problems = append(
				problems,
				fmt.Sprintf(
					"%s: blob not retrievable: %v",
					layer.Digest,
					err,
				),
			)
			continue
		}

		actualDigest := sha256Digest(blob)

		if actualDigest != layer.Digest {
			problems = append(
				problems,
				fmt.Sprintf(
					"%s: digest mismatch (actual %s)",
					layer.Digest,
					actualDigest,
				),
			)
		}

		if int64(len(blob)) != layer.Size {
			problems = append(
				problems,
				fmt.Sprintf(
					"%s: size mismatch (expected %d, actual %d)",
					layer.Digest,
					layer.Size,
					len(blob),
				),
			)
		}
	}

	if len(problems) > 0 {
		report.Fail(
			component.Name+": "+strings.Join(problems, "; "),
			"Custom deployment OCI artifact contains missing or invalid blobs.",
		)
		return
	}

	report.Pass(
		fmt.Sprintf(
			"%s: %d verified OCI blob(s)",
			component.Name,
			len(manifest.Layers),
		),
		"Custom deployment workload artifacts are packaged in retrievable OCI blobs.",
	)
}

// ValidateConfigurationParts reports MARGO-APP-APPDESC-038: when configuration
// is present, it includes sections and schema. It reads configuration's own
// keys only (the rule engine would also find the schema of a setting).
func ValidateConfigurationParts(
	raw map[string]any,
	report *ValidationReport,
) {
	config, present := raw["configuration"]

	for _, part := range []string{"sections", "schema"} {
		report.Check(crAppDesc038, "configuration."+part, "array", "Required when configuration is present")

		if !present {
			report.Mark(statusNA, "-", "No configuration in the Application Description.")
			continue
		}

		fields, _ := config.(map[string]any)
		value, ok := fields[part]
		if !ok {
			report.Fail("(missing)", "When configuration is present, it MUST include "+part+".")
			continue
		}

		report.Pass(formatActual(value), "configuration includes "+part+".")
	}
}

func ValidateExtensionPlacement(
	raw map[string]any,
	report *ValidationReport,
) {
	// rc.3: an extension defined by a WFM supplier sits at the root of the
	// Application Description (MARGO-APP-APPDESC-046); one defined by a device
	// supplier sits at the root of a deployment profile or of a component
	// (MARGO-APP-APPDESC-047). Who defined an extension is not visible, so an
	// extension inside deploymentProfiles is judged against APPDESC-047 and any
	// other one against APPDESC-046.
	deviceRoot := regexp.MustCompile(
		`^` + fieldDeploymentProfiles + `\[\d+\](\.components\[\d+\])?$`,
	)

	var wfm, device, wfmBad, deviceBad []string

	var walk func(node any, path string)

	walk = func(node any, path string) {
		switch value := node.(type) {
		case map[string]any:
			for key, child := range value {
				if strings.HasPrefix(key, extensionPrefix) {
					where := key
					if path != "" {
						where = path + "." + key
					}

					if strings.HasPrefix(path, fieldDeploymentProfiles) {
						device = append(device, where)
						if !deviceRoot.MatchString(path) {
							deviceBad = append(deviceBad, where)
						}
					} else {
						wfm = append(wfm, where)
						if path != "" {
							wfmBad = append(wfmBad, where)
						}
					}

					// Extension content is free-form.
					continue
				}

				childPath := key
				if path != "" {
					childPath = path + "." + key
				}

				walk(child, childPath)
			}

		case []any:
			for index, child := range value {
				walk(child, fmt.Sprintf("%s[%d]", path, index))
			}
		}
	}

	walk(raw, "")

	placement := func(crId, field, expected string, found, bad []string, rule string) {
		report.Check(crId, field, "extensions", expected)

		if len(found) == 0 {
			report.Mark(statusNA, "-", "No extensions defined here.")
			return
		}

		if len(bad) > 0 {
			sort.Strings(bad)
			report.Fail(strings.Join(bad, ", "), rule)
			return
		}

		report.Pass("valid placement", "Extensions are declared only in allowed locations.")
	}

	placement(crAppDesc046, "Extension placement (WFM supplier extensions)",
		"Root of the Application Description", wfm, wfmBad,
		"A specification extension defined by a WFM supplier MUST be added at the root of the Application Description.")
	placement(crAppDesc047, "Extension placement (device supplier extensions)",
		"Root of a deployment profile or component", device, deviceBad,
		"A specification extension defined by a device supplier MUST be added at the root of a deploymentProfile or component object.")
}

func WithPulledHelmChart(
	repository string,
	revision string,
	fn func(chartDir string) error,
) error {
	if !strings.HasPrefix(repository, schemeOCI) {
		return fmt.Errorf(
			"Helm repository must start with oci://",
		)
	}

	if revision == "" {
		return fmt.Errorf(
			"Helm chart revision is missing",
		)
	}

	dir, err := os.MkdirTemp("", "helm-chart-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	cmd := exec.Command(
		"helm",
		"pull",
		repository,
		"--version",
		revision,
		"--untar",
		"--untardir",
		dir,
	)

	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf(
			"helm pull failed: %v: %s",
			err,
			strings.TrimSpace(string(output)),
		)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		chartDir := filepath.Join(dir, entry.Name())

		if _, err := os.Stat(
			filepath.Join(chartDir, helmChartFile),
		); err != nil {
			continue
		}

		if err := unpackHelmSubcharts(chartDir); err != nil {
			return err
		}

		return fn(chartDir)
	}

	return fmt.Errorf(
		"Chart.yaml not found in pulled Helm chart",
	)
}

func unpackHelmSubcharts(chartDir string) error {
	return filepath.Walk(
		chartDir,
		func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}

			if info.IsDir() ||
				!strings.HasSuffix(
					strings.ToLower(info.Name()),
					".tgz",
				) {
				return nil
			}

			if filepath.Base(filepath.Dir(path)) != helmSubchartsDir {
				return nil
			}

			file, err := os.Open(path)
			if err != nil {
				return err
			}
			defer file.Close()

			gz, err := gzip.NewReader(file)
			if err != nil {
				return err
			}
			defer gz.Close()

			tarReader := tar.NewReader(gz)
			destination := filepath.Dir(path)

			for {
				header, err := tarReader.Next()

				if errors.Is(err, io.EOF) {
					break
				}

				if err != nil {
					return err
				}

				name := filepath.Clean(
					filepath.FromSlash(header.Name),
				)

				if filepath.IsAbs(name) ||
					name == ".." ||
					strings.HasPrefix(
						name,
						".."+string(os.PathSeparator),
					) {
					return fmt.Errorf(
						"unsafe subchart entry: %s",
						header.Name,
					)
				}

				target := filepath.Join(destination, name)

				switch header.Typeflag {
				case tar.TypeDir:
					if err := os.MkdirAll(target, 0755); err != nil {
						return err
					}

				case tar.TypeReg, tar.TypeRegA:
					if err := os.MkdirAll(
						filepath.Dir(target),
						0755,
					); err != nil {
						return err
					}

					out, err := os.OpenFile(
						target,
						os.O_CREATE|os.O_EXCL|os.O_WRONLY,
						0644,
					)
					if err != nil {
						return err
					}

					_, copyErr := io.Copy(
						out,
						io.LimitReader(
							tarReader,
							maxSubchartFileSize,
						),
					)

					closeErr := out.Close()

					if copyErr != nil {
						return copyErr
					}

					if closeErr != nil {
						return closeErr
					}

				case tar.TypeXHeader, tar.TypeXGlobalHeader:
					continue

				default:
					return fmt.Errorf(
						"unsupported subchart entry type: %s",
						header.Name,
					)
				}
			}

			return nil
		},
	)
}

func ValidateHelmComponents(
	app *ApplicationDescription,
	report *ValidationReport,
) {
	for _, profile := range app.DeploymentProfile {
		if profile.Type != deploymentTypeHelm {
			continue
		}

		for _, component := range profile.Components {
			repository, _ := component.Properties[fieldRepository].(string)
			revision, _ := component.Properties[fieldRevision].(string)

			err := WithPulledHelmChart(
				repository,
				revision,
				func(chartDir string) error {
					ValidateHelmChartAPIVersion(
						chartDir,
						component.Name,
						report,
					)

					ValidateHelmLookup(
						chartDir,
						component.Name,
						report,
					)

					docs, renderErr := renderHelmChart(
						chartDir,
						component.Name,
						app.Parameters,
						true,
					)

					ValidateHelmHooks(
						chartDir,
						component.Name,
						docs,
						renderErr,
						report,
					)

					ValidateHelmCRDs(
						chartDir,
						component.Name,
						docs,
						renderErr,
						report,
					)

					return nil
				},
			)

			if err != nil {
				markHelmChecksNotRun(
					component.Name,
					err,
					report,
				)
			}
		}
	}
}

func markHelmChecksNotRun(
	componentName string,
	err error,
	report *ValidationReport,
) {
	checks := []struct {
		id   string
		name string
	}{
		{crDeviceReq001, "Chart API version"},
		{crAppDesc050, "Helm lookup"},
		{crAppDesc051, "Helm hooks"},
		{crAppDesc052, "Helm CRDs"},
	}

	for _, item := range checks {
		report.Check(
			item.id,
			fmt.Sprintf("%s (%s)", item.name, componentName),
			deploymentTypeHelm,
			"Chart available for inspection",
		)

		report.Mark(
			statusNotRun,
			"-",
			err.Error(),
		)
	}
}

func ValidateHelmChartAPIVersion(
	chartDir string,
	componentName string,
	report *ValidationReport,
) {
	report.Check(
		"CAND-APP-DEVREQ-001",
		"Chart.yaml apiVersion ("+componentName+")",
		"helm",
		"v2",
	)

	data, err := os.ReadFile(filepath.Join(chartDir, "Chart.yaml"))
	if err != nil {
		report.Fail("(missing)", err.Error())
		return
	}

	var chart struct {
		APIVersion string `yaml:"apiVersion"`
	}

	if err := yaml.Unmarshal(data, &chart); err != nil {
		report.Fail("invalid YAML", err.Error())
		return
	}

	if chart.APIVersion != "v2" {
		report.Fail(
			chart.APIVersion,
			"Helm chart MUST use Chart API version v2.",
		)
		return
	}

	report.Pass("v2", "Helm chart uses API version v2.")
}

// chartRelPath shows a file of a pulled chart as <chart>/<path>, without the
// temporary folder the chart was pulled into.
func chartRelPath(chartDir string, path string) string {
	rel, err := filepath.Rel(filepath.Dir(chartDir), path)
	if err != nil {
		return path
	}

	return filepath.ToSlash(rel)
}

func ValidateHelmLookup(
	chartDir string,
	componentName string,
	report *ValidationReport,
) {
	report.Check(
		crAppDesc050,
		"Helm lookup ("+componentName+")",
		deploymentTypeHelm,
		"No Helm lookup template function",
	)

	actionRegex := regexp.MustCompile(`(?s)\{\{-?(.*?)-?\}\}`)
	lookupRegex := regexp.MustCompile(`(^|[\s(])lookup([\s)])`)

	var findings []string
	inspected := 0

	err := filepath.Walk(
		chartDir,
		func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}

			if info.IsDir() ||
				!strings.Contains(
					filepath.ToSlash(path),
					helmTemplatesDir,
				) {
				return nil
			}

			inspected++

			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}

			lines := strings.Split(string(data), "\n")

			for lineIndex, line := range lines {
				actions := actionRegex.FindAllStringSubmatch(line, -1)

				for _, action := range actions {
					body := strings.TrimSpace(
						strings.TrimSuffix(action[1], "-"),
					)

					if strings.HasPrefix(body, "/*") {
						continue
					}

					if lookupRegex.MatchString(body) {
						findings = append(
							findings,
							fmt.Sprintf(
								"%s:%d",
								chartRelPath(chartDir, path),
								lineIndex+1,
							),
						)
					}
				}
			}

			return nil
		},
	)

	if err != nil {
		report.Mark(
			statusNotRun,
			"-",
			err.Error(),
		)
		return
	}

	if inspected == 0 {
		report.Mark(
			statusNotRun,
			"-",
			"No Helm template files were inspected.",
		)
		return
	}

	if len(findings) > 0 {
		report.Fail(
			strings.Join(findings, ", "),
			"A Helm-based application MUST NOT rely on the Helm lookup template function.",
		)
		return
	}

	report.Pass(
		fmt.Sprintf("%d template file(s) inspected", inspected),
		"No Helm lookup function found.",
	)
}

func ValidateHelmHooks(
	chartDir string,
	componentName string,
	docs []any,
	renderErr error,
	report *ValidationReport,
) {
	report.Check(
		crAppDesc051,
		"Helm hooks ("+componentName+")",
		deploymentTypeHelm,
		"No Helm hooks in source or rendered manifests",
	)

	var findings []string

	err := filepath.Walk(
		chartDir,
		func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}

			if info.IsDir() ||
				!strings.Contains(filepath.ToSlash(path), helmTemplatesDir) {
				return nil
			}

			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}

			if strings.Contains(string(data), helmHookAnnotation) {
				findings = append(findings, "source: "+chartRelPath(chartDir, path))
			}

			return nil
		},
	)

	if err != nil {
		report.Mark(statusNotRun, "-", err.Error())
		return
	}

	for _, doc := range docs {
		obj, ok := doc.(map[string]any)
		if !ok {
			continue
		}

		metadata, _ := obj["metadata"].(map[string]any)
		annotations, _ := metadata["annotations"].(map[string]any)

		if hook, exists := annotations[helmHookAnnotation]; exists {
			findings = append(
				findings,
				fmt.Sprintf(
					"rendered: %v/%v hook=%v",
					obj["kind"],
					metadata["name"],
					hook,
				),
			)
		}
	}

	if len(findings) > 0 {
		report.Fail(
			strings.Join(findings, "; "),
			"A Helm-based application MUST NOT rely on Helm hooks.",
		)
		return
	}

	if renderErr != nil {
		report.Mark(statusNotRun, "-", renderErr.Error())
		return
	}

	report.Pass(
		"none",
		"No Helm hooks found in source or rendered manifests.",
	)
}

func ValidateHelmCRDs(
	chartDir string,
	componentName string,
	docs []any,
	renderErr error,
	report *ValidationReport,
) {
	report.Check(
		crAppDesc052,
		"Helm CRDs ("+componentName+")",
		deploymentTypeHelm,
		"No CRD installation or management",
	)

	var findings []string

	err := filepath.Walk(
		chartDir,
		func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}

			if info.IsDir() && info.Name() == helmCRDsDir {
				findings = append(
					findings,
					"CRD directory: "+chartRelPath(chartDir, path),
				)
			}

			return nil
		},
	)

	if err != nil {
		report.Mark(statusNotRun, "-", err.Error())
		return
	}

	for _, doc := range docs {
		obj, ok := doc.(map[string]any)
		if !ok {
			continue
		}

		if obj["kind"] == "CustomResourceDefinition" {
			metadata, _ := obj["metadata"].(map[string]any)

			findings = append(
				findings,
				fmt.Sprintf(
					"rendered CRD: %v",
					metadata["name"],
				),
			)
		}
	}

	if len(findings) > 0 {
		report.Fail(
			strings.Join(findings, "; "),
			"A Helm-based application MUST NOT install or manage CRDs through Helm.",
		)
		return
	}

	if renderErr != nil {
		report.Mark(statusNotRun, "-", renderErr.Error())
		return
	}

	report.Pass(
		"none",
		"No Helm CRD installation or management detected.",
	)
}

func ValidateCustomProfileEligibilityRules(
	raw map[string]any,
	report *ValidationReport,
) {
	profiles, ok := raw[fieldDeploymentProfiles].([]any)
	if !ok {
		return
	}

	for _, profileRaw := range profiles {
		profile, ok := profileRaw.(map[string]any)
		if !ok {
			continue
		}

		profileType, _ := profile["type"].(string)
		if profileType != deploymentTypeCustom {
			continue
		}

		profileID, _ := profile["id"].(string)

		report.Check(
			crAppDesc044,
			profileID,
			"custom deployment",
			"Custom profiles must define eligibility rules with label selectors",
		)

		deviceConstraints, ok := profile[fieldDeviceConstraints].(map[string]any)
		if !ok {
			report.Fail(
				"(missing)",
				"deviceConstraints is required for custom deployment profiles.",
			)
			continue
		}

		rules, ok := deviceConstraints[fieldEligibilityRules].([]any)
		if !ok || len(rules) == 0 {
			report.Fail(
				"0 rules",
				"Custom deployment profiles MUST define at least one eligibility rule.",
			)
			continue
		}

		valid := true

		for index, ruleRaw := range rules {
			rule, ok := ruleRaw.(map[string]any)
			if !ok {
				valid = false

				report.Fail(
					fmt.Sprintf("rule %d", index),
					"Invalid eligibility rule.",
				)
				break
			}

			labelSelector, ok := rule[fieldLabelSelector].(map[string]any)
			if !ok {
				valid = false

				report.Fail(
					fmt.Sprintf("rule %d", index),
					"Every eligibility rule MUST contain a labelSelector.",
				)
				break
			}

			expressions, ok := labelSelector[fieldMatchExpressions].([]any)
			if !ok || len(expressions) == 0 {
				valid = false

				report.Fail(
					fmt.Sprintf("rule %d", index),
					"labelSelector.matchExpressions MUST contain one or more expressions.",
				)
				break
			}
		}

		if valid {
			report.Pass(
				fmt.Sprintf("%d rule(s)", len(rules)),
				"Every eligibility rule defines a valid label selector.",
			)
		}
	}
}

func ValidateLabelSelectors(
	raw map[string]any,
	report *ValidationReport,
) {
	profiles, _ := raw[fieldDeploymentProfiles].([]any)
	foundLabelSelector := false

	for profileIndex, profileRaw := range profiles {
		profile, ok := profileRaw.(map[string]any)
		if !ok {
			continue
		}

		constraints, _ := profile[fieldDeviceConstraints].(map[string]any)
		rules, _ := constraints[fieldEligibilityRules].([]any)

		for ruleIndex, ruleRaw := range rules {
			rule, ok := ruleRaw.(map[string]any)
			if !ok {
				continue
			}

			selector, exists := rule[fieldLabelSelector]
			if !exists {
				continue
			}

			foundLabelSelector = true

			labelSelector, ok := selector.(map[string]any)
			if !ok {
				report.Check(
					crAppDesc016,
					fmt.Sprintf(
						"Label selector key (profile %d, rule %d)",
						profileIndex,
						ruleIndex,
					),
					"label",
					"Exact device capability label key",
				)

				report.Fail(
					"(invalid labelSelector)",
					"labelSelector must be an object.",
				)

				report.Check(
					crAppDesc017,
					fmt.Sprintf(
						"Label selector value (profile %d, rule %d)",
						profileIndex,
						ruleIndex,
					),
					"label",
					"Supported label value type",
				)

				report.Fail(
					"(invalid labelSelector)",
					"labelSelector must be an object.",
				)

				continue
			}

			expressions, _ := labelSelector[fieldMatchExpressions].([]any)

			for exprIndex, exprRaw := range expressions {
				expr, ok := exprRaw.(map[string]any)
				if !ok {
					continue
				}

				field := fmt.Sprintf(
					"deploymentProfiles[%d].eligibilityRules[%d].labelSelector.matchExpressions[%d]",
					profileIndex,
					ruleIndex,
					exprIndex,
				)

				key, _ := expr[fieldKey].(string)
				operator, _ := expr[fieldOperator].(string)

				report.Check(
					crAppDesc016,
					field+".key",
					"label",
					"Exact device capability label dictionary key",
				)

				switch {
				case key == "":
					report.Mark(
						statusWarn,
						"(empty)",
						"Label key is empty. Actual device label resolution was not verified.",
					)

				case strings.HasPrefix(key, "/"):
					report.Mark(
						statusWarn,
						key,
						"Key looks like a property JSON Pointer. Actual device label resolution was not verified.",
					)

				default:
					report.Pass(
						key,
						"Label key format is valid. Actual device label existence was not verified.",
					)
				}

				report.Check(
					crAppDesc017,
					field,
					"label value",
					"String, number, boolean, or array of strings/numbers",
				)

				if operator == operatorContainsAll ||
					operator == operatorContainsAny {
					report.Fail(
						operator,
						"Label selectors cannot use object-array operators.",
					)
					continue
				}

				if _, exists := expr[fieldItemSelector]; exists {
					report.Fail(
						fieldItemSelector,
						"Label selectors cannot contain itemSelector.",
					)
					continue
				}

				values, hasValues := expr[fieldValues].([]any)
				valid := true

				if hasValues {
					for _, value := range values {
						switch value.(type) {
						case string, int, int64, float64, bool:
						default:
							valid = false
						}
					}
				}

				if !valid {
					report.Fail(
						fmt.Sprintf("%v", values),
						"Unsupported label selector value type.",
					)
					continue
				}

				report.Pass(
					operator,
					"Label expression uses supported types. Actual device label value type was not verified.",
				)
			}
		}
	}

	if !foundLabelSelector {
		report.Check(
			crAppDesc016,
			"Label selector key",
			"label",
			"Exact device capability label key",
		)

		report.Mark(
			statusNA,
			"no labelSelector",
			"No labelSelector is declared in the Application Description.",
		)

		report.Check(
			crAppDesc017,
			"Label selector value",
			"label",
			"Supported device capability label value type",
		)

		report.Mark(
			statusNA,
			"no labelSelector",
			"No labelSelector is declared in the Application Description.",
		)
	}
}

func ValidateCapacityConstraints(
	raw map[string]any,
	report *ValidationReport,
) {
	profiles, _ := raw[fieldDeploymentProfiles].([]any)

	for index, profileRaw := range profiles {
		profile, ok := profileRaw.(map[string]any)
		if !ok {
			continue
		}

		profileID, _ := profile["id"].(string)

		constraints, _ := profile[fieldDeviceConstraints].(map[string]any)
		capacity, _ := constraints[fieldCapacityRequirements].(map[string]any)

		selectorCapacity := collectSelectorCapacity(constraints)

		var overlaps []string

		for _, name := range []string{
			capacityCPU,
			capacityMemory,
			capacityStorage,
		} {
			_, hasCapacity := capacity[name]

			if hasCapacity && selectorCapacity[name] {
				overlaps = append(overlaps, name)
			}
		}

		report.Check(
			crAppDesc054,
			fmt.Sprintf("Capacity overlap (%s, %d)", profileID, index),
			"capacity",
			"Same capacity SHOULD NOT be expressed twice",
		)

		if len(overlaps) > 0 {
			report.Mark(
				statusWarn,
				strings.Join(overlaps, ", "),
				"Capacity is defined through both capacityRequirements and propertySelector.",
			)
		} else {
			report.Pass(
				"none",
				"No duplicate capacity constraints found.",
			)
		}

		report.Check(
			crAppDesc056,
			"Capacity expression ("+profileID+")",
			"capacity",
			"MAY use capacityRequirements or propertySelector",
		)

		var forms []string

		if len(capacity) > 0 {
			forms = append(forms, fieldCapacityRequirements)
		}

		if len(selectorCapacity) > 0 {
			forms = append(forms, fieldPropertySelector)
		}

		if len(forms) == 0 {
			forms = append(forms, "none")
		}

		report.Mark(
			statusInfo,
			strings.Join(forms, " + "),
			"Capacity constraint expression method.",
		)
	}
}

func collectSelectorCapacity(
	constraints map[string]any,
) map[string]bool {
	result := make(map[string]bool)

	rules, _ := constraints[fieldEligibilityRules].([]any)

	for _, ruleRaw := range rules {
		rule, ok := ruleRaw.(map[string]any)
		if !ok {
			continue
		}

		selector, _ := rule[fieldPropertySelector].(map[string]any)
		expressions, _ := selector[fieldMatchExpressions].([]any)

		for _, expressionRaw := range expressions {
			expression, ok := expressionRaw.(map[string]any)
			if !ok {
				continue
			}

			key, _ := expression[fieldKey].(string)

			switch {
			case key == "/cpus" || strings.HasPrefix(key, "/cpus/"):
				result[capacityCPU] = true

			case key == "/memory":
				result[capacityMemory] = true

			case key == "/storage":
				result[capacityStorage] = true
			}
		}
	}

	return result
}

func ValidateOptionalAppDescriptionFeatures(
	raw map[string]any,
	report *ValidationReport,
) {
	profiles, _ := raw[fieldDeploymentProfiles].([]any)

	var customProfiles []string

	for profileIndex, profileRaw := range profiles {
		profile, ok := profileRaw.(map[string]any)
		if !ok {
			continue
		}

		profileID, _ := profile["id"].(string)
		profileType, _ := profile["type"].(string)

		if profileType == deploymentTypeCustom {
			customProfiles = append(customProfiles, profileID)
		}

		validateOptionalEligibilitySelectors(
			profile,
			profileID,
			profileIndex,
			report,
		)
	}

	report.Check(
		crAppDesc059,
		"Custom deployment usage",
		"deployment",
		"MAY use custom deployment formats",
	)

	if len(customProfiles) == 0 {
		report.Mark(
			statusInfo,
			"none",
			"Application does not declare a custom deployment profile.",
		)
		return
	}

	report.Mark(
		statusInfo,
		strings.Join(customProfiles, ", "),
		"Application declares custom deployment profiles.",
	)
}

func validateOptionalEligibilitySelectors(
	profile map[string]any,
	profileID string,
	profileIndex int,
	report *ValidationReport,
) {
	constraints, _ := profile[fieldDeviceConstraints].(map[string]any)
	rules, _ := constraints[fieldEligibilityRules].([]any)

	for ruleIndex, ruleRaw := range rules {
		rule, ok := ruleRaw.(map[string]any)
		if !ok {
			continue
		}

		_, hasProperty := rule[fieldPropertySelector]
		_, hasLabel := rule[fieldLabelSelector]

		selectorType := "none"

		switch {
		case hasProperty && hasLabel:
			selectorType = "propertySelector + labelSelector"

		case hasProperty:
			selectorType = fieldPropertySelector

		case hasLabel:
			selectorType = fieldLabelSelector
		}

		report.Check(
			crAppDesc057,
			fmt.Sprintf(
				"Eligibility selectors (%s, profile %d, rule %d)",
				profileID,
				profileIndex,
				ruleIndex,
			),
			"eligibility",
			"MAY contain propertySelector, labelSelector, or both",
		)

		report.Mark(
			statusInfo,
			selectorType,
			"Eligibility rule selector configuration.",
		)
	}
}

func ValidateExtensionOptionalNames(
	raw map[string]any,
	report *ValidationReport,
) {
	var extensionNames []string

	var walkExtensions func(any)

	walkExtensions = func(node any) {
		switch value := node.(type) {

		case map[string]any:
			for key, child := range value {

				if strings.HasPrefix(key, extensionPrefix) {

					if strings.HasSuffix(key, "-extensions") {
						uniqueName := strings.TrimSuffix(
							strings.TrimPrefix(key, extensionPrefix),
							"-extensions",
						)

						if strings.ContainsAny(uniqueName, "0123456789-") {
							extensionNames = append(
								extensionNames,
								key,
							)
						}
					}

					// Extension content is free-form.
					continue
				}

				walkExtensions(child)
			}

		case []any:
			for _, child := range value {
				walkExtensions(child)
			}
		}
	}

	walkExtensions(raw)

	report.Check(
		crExt007,
		"Extension names with digits or dashes",
		"extensions",
		"MAY contain lowercase letters, digits and dashes",
	)

	if len(extensionNames) == 0 {
		report.Mark(
			statusInfo,
			"none",
			"No extension names using digits or dashes were declared.",
		)
		return
	}

	report.Mark(
		statusInfo,
		strings.Join(extensionNames, ", "),
		"Extension names containing digits or dashes are permitted.",
	)
}

// ValidateOptionalNameDashes reports the use of two MAY permissions:
// dashes in the Application Description id (MARGO-APP-APPDESC-055) and
// dashes in component names (MARGO-APP-APPDESC-058). The naming rules
// themselves are judged by the id and component name checks.
func ValidateOptionalNameDashes(
	raw map[string]any,
	report *ValidationReport,
) {
	id, _ := raw["id"].(string)

	report.Check(
		crAppDesc055,
		"id",
		"string",
		"MAY contain dashes",
	)

	if strings.Contains(id, "-") {
		report.Mark(statusInfo, id, "The id uses dashes.")
	} else {
		report.Mark(statusInfo, orMissing(id), "The id does not use dashes.")
	}

	var dashed []string

	profiles, _ := raw[fieldDeploymentProfiles].([]any)
	for _, profileRaw := range profiles {
		profile, _ := profileRaw.(map[string]any)
		components, _ := profile["components"].([]any)

		for _, componentRaw := range components {
			component, _ := componentRaw.(map[string]any)
			name, _ := component["name"].(string)

			if strings.Contains(name, "-") {
				dashed = append(dashed, name)
			}
		}
	}

	report.Check(
		crAppDesc058,
		"deploymentProfiles.components.name",
		"string",
		"MAY contain dashes",
	)

	if len(dashed) == 0 {
		report.Mark(statusInfo, "none", "No component name uses dashes.")
		return
	}

	report.Mark(
		statusInfo,
		strings.Join(dedupe(dashed), ", "),
		"Component names use dashes.",
	)
}
