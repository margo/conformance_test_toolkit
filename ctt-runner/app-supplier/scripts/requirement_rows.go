package main

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Checks for requirements that used to share a report row with other
// requirement IDs. Every row written here carries exactly one requirement ID.

const (
	crAppDesc003 = "MARGO-APP-APPDESC-003"
	crAppDesc035 = "MARGO-APP-APPDESC-035"
	crAppDesc043 = "MARGO-APP-APPDESC-043"
	crAppDesc048 = "MARGO-APP-APPDESC-048"
	crAppDesc049 = "MARGO-APP-APPDESC-049"
	crAppDesc053 = "MARGO-APP-APPDESC-053"
	crExt002     = "MARGO-APP-EXT-002"
	crExt003     = "MARGO-APP-EXT-003"
	crExt004     = "MARGO-APP-EXT-004"
	crExt005     = "MARGO-APP-EXT-005"

	// Candidate requirements that judge something no MARGO ID covers.
	crCandAppDesc002 = "CAND-APP-APPDESC-002"
	crCandAppDesc009 = "CAND-APP-APPDESC-009"
	crCandAppDesc010 = "CAND-APP-APPDESC-010"

	maxIDLength = 200
)

var (
	forbiddenNameChars = regexp.MustCompile(`[A-Z_.]`)
	lowercaseDashName  = regexp.MustCompile(`^[a-z0-9-]+$`)
	extensionUniqueOK  = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	noSpecialChars     = regexp.MustCompile(`^[A-Za-z0-9-]*$`)
)

// ValidateRequirementRows runs the checks of this file.
func ValidateRequirementRows(
	raw map[string]any,
	report *ValidationReport,
) {
	validateMetadataPresent(raw, report)
	validateIDNaming(raw, report)
	validateComponentNaming(raw, report)
	validateCustomProfileType(raw, report)
	validateCustomBlobLocation(raw, report)
	validateParameterTargets(raw, report)
	validateArrayOfObjectsOperators(raw, report)
}

// MARGO-APP-APPDESC-003: the Application Description includes metadata.
func validateMetadataPresent(
	raw map[string]any,
	report *ValidationReport,
) {
	report.Check(crAppDesc003, "metadata", "map", "Required")

	if _, ok := raw["metadata"].(map[string]any); ok {
		report.Pass("metadata", "The Application Description includes metadata.")
		return
	}

	report.Fail("(missing)", "The Application Description MUST include metadata.")
}

// MARGO-APP-APPDESC-048 / -049 and CAND-APP-APPDESC-002: naming of id.
// The presence of id is MARGO-APP-APPDESC-002 (rule engine).
func validateIDNaming(
	raw map[string]any,
	report *ValidationReport,
) {
	id, _ := raw["id"].(string)

	if id == "" {
		report.MarkEach(
			[]string{crAppDesc048, crAppDesc049, crCandAppDesc002},
			"id", "string", "Naming of id",
			statusNotRun, "(missing)",
			"Not run because the Application Description has no id (MARGO-APP-APPDESC-002).",
		)
		return
	}

	nameCharRows(report, crAppDesc048, crCandAppDesc002, "id", id)

	report.Check(crAppDesc049, "id", "string", fmt.Sprintf("At most %d characters", maxIDLength))

	if n := utf8.RuneCountInString(id); n > maxIDLength {
		report.Fail(fmt.Sprintf("%d characters", n), fmt.Sprintf("The id MUST NOT be longer than %d characters.", maxIDLength))
	} else {
		report.Pass(fmt.Sprintf("%d characters", n), "The id is not longer than 200 characters.")
	}
}

// MARGO-APP-APPDESC-053 and CAND-APP-APPDESC-010: naming of component names.
// The presence of name is MARGO-APP-APPDESC-030 (rule engine).
func validateComponentNaming(
	raw map[string]any,
	report *ValidationReport,
) {
	for _, name := range componentNames(raw) {
		nameCharRows(report, crAppDesc053, crCandAppDesc010, "component.name ("+name+")", name)
	}
}

// nameCharRows writes the two character rows of a name: the MUST NOT on
// uppercase letters, underscores and periods, and the candidate rule that
// allows only lowercase letters, digits and dashes.
func nameCharRows(
	report *ValidationReport,
	mustNotID string,
	allowedID string,
	field string,
	value string,
) {
	report.Check(mustNotID, field, "string", "No uppercase letters, underscores or periods")

	if bad := forbiddenNameChars.FindAllString(value, -1); len(bad) > 0 {
		report.Fail(value, "Contains "+strings.Join(dedupe(bad), " ")+"; uppercase letters, underscores and periods are not allowed.")
	} else {
		report.Pass(value, "No uppercase letters, underscores or periods.")
	}

	report.Check(allowedID, field, "string", "Only lowercase letters, digits and dashes")

	if lowercaseDashName.MatchString(value) {
		report.Pass(value, "Only lowercase letters, digits and dashes.")
	} else {
		report.Fail(value, "Only lowercase letters, digits and dashes are allowed.")
	}
}

// componentNames returns the non-empty component names of all profiles.
func componentNames(
	raw map[string]any,
) []string {
	var names []string

	profiles, _ := raw[fieldDeploymentProfiles].([]any)

	for _, profileRaw := range profiles {
		profile, _ := profileRaw.(map[string]any)
		components, _ := profile["components"].([]any)

		for _, componentRaw := range components {
			component, _ := componentRaw.(map[string]any)

			if name, _ := component["name"].(string); name != "" {
				names = append(names, name)
			}
		}
	}

	return names
}

// MARGO-APP-APPDESC-043: a profile with a custom deployment format sets type
// to custom. A type other than helm or compose is a custom format.
// The allowed values of type are MARGO-APP-APPDESC-010 (rule engine).
func validateCustomProfileType(
	raw map[string]any,
	report *ValidationReport,
) {
	profiles, _ := raw[fieldDeploymentProfiles].([]any)
	rows := 0

	for index, profileRaw := range profiles {
		profile, _ := profileRaw.(map[string]any)
		profileType, _ := profile["type"].(string)

		if profileType == "" || profileType == deploymentTypeHelm || profileType == "compose" {
			continue
		}

		rows++
		report.Check(crAppDesc043, fmt.Sprintf("deploymentProfiles[%d].type", index), "string", "custom")

		if profileType == deploymentTypeCustom {
			report.Pass(profileType, "The custom deployment profile sets type to custom.")
		} else {
			report.Fail(profileType, "A deployment profile that uses a custom deployment format MUST set type to custom.")
		}
	}

	if rows == 0 {
		report.Check(crAppDesc043, "deploymentProfiles.type", "string", "custom")
		report.Mark(statusNA, "-", "No deployment profile uses a custom deployment format.")
	}
}

// MARGO-APP-EXT-002: a custom OCI blob is located with repository and revision.
func validateCustomBlobLocation(
	raw map[string]any,
	report *ValidationReport,
) {
	profiles, _ := raw[fieldDeploymentProfiles].([]any)
	rows := 0

	for _, profileRaw := range profiles {
		profile, _ := profileRaw.(map[string]any)

		if profileType, _ := profile["type"].(string); profileType != deploymentTypeCustom {
			continue
		}

		components, _ := profile["components"].([]any)

		for _, componentRaw := range components {
			component, _ := componentRaw.(map[string]any)
			name, _ := component["name"].(string)
			properties, _ := component["properties"].(map[string]any)

			rows++
			report.Check(crExt002, fmt.Sprintf("custom component '%s'", orMissing(name)), "properties", "repository and revision")

			var missing []string

			for _, field := range []string{fieldRepository, fieldRevision} {
				if value, _ := properties[field].(string); value == "" {
					missing = append(missing, field)
				}
			}

			if len(missing) > 0 {
				report.Fail("missing "+strings.Join(missing, ", "), "The location of a custom OCI blob MUST be described with the component properties repository and revision.")
			} else {
				report.Pass(fmt.Sprintf("%v:%v", properties[fieldRepository], properties[fieldRevision]), "The custom OCI blob is located with repository and revision.")
			}

		}
	}

	if rows == 0 {
		report.Check(crExt002, "custom component", "properties", "repository and revision")
		report.Mark(statusNA, "-", "The Application Description has no custom deployment profile.")
	}
}

// MARGO-APP-APPDESC-035: each parameter includes targets. That each target
// names existing components is MARGO-APP-APPDESC-037 (rule engine).
func validateParameterTargets(
	raw map[string]any,
	report *ValidationReport,
) {
	parameters, _ := raw["parameters"].(map[string]any)

	if len(parameters) == 0 {
		report.Check(crAppDesc035, "parameters.targets", "array", "Required for each parameter")
		report.Mark(statusNA, "-", "The Application Description declares no parameters.")
		return
	}

	for _, name := range sortedKeys(parameters) {
		parameter, _ := parameters[name].(map[string]any)

		report.Check(crAppDesc035, "parameters."+name+".targets", "array", "Required")

		if targets, ok := parameter["targets"].([]any); ok && len(targets) > 0 {
			report.Pass(fmt.Sprintf("%d target(s)", len(targets)), "The parameter includes targets.")
		} else {
			report.Fail("(missing)", "Each parameter MUST include targets.")
		}
	}
}

// CAND-APP-APPDESC-009: a property selector on an array of objects uses
// ContainsAll or ContainsAny.
func validateArrayOfObjectsOperators(
	raw map[string]any,
	report *ValidationReport,
) {
	profiles, _ := raw[fieldDeploymentProfiles].([]any)
	rows := 0

	for profileIndex, profileRaw := range profiles {
		profile, _ := profileRaw.(map[string]any)
		constraints, _ := profile[fieldDeviceConstraints].(map[string]any)
		rules, _ := constraints[fieldEligibilityRules].([]any)

		for ruleIndex, ruleRaw := range rules {
			rule, _ := ruleRaw.(map[string]any)
			selector, _ := rule[fieldPropertySelector].(map[string]any)
			expressions, _ := selector[fieldMatchExpressions].([]any)

			for exprIndex, exprRaw := range expressions {
				expr, _ := exprRaw.(map[string]any)
				key, _ := expr[fieldKey].(string)

				if kind, status := resolveCapabilityType(key); status != "known" || kind != "array[object]" {
					continue
				}

				rows++
				operator, _ := expr[fieldOperator].(string)

				report.Check(
					crCandAppDesc009,
					fmt.Sprintf("deploymentProfiles[%d].eligibilityRules[%d].propertySelector.matchExpressions[%d]", profileIndex, ruleIndex, exprIndex),
					"operator",
					"ContainsAll or ContainsAny for "+key,
				)

				if operator == operatorContainsAll || operator == operatorContainsAny {
					report.Pass(operator, "The array of objects is matched with "+operator+".")
				} else {
					report.Fail(orMissing(operator), key+" is an array of objects; the expression MUST use ContainsAll or ContainsAny.")
				}
			}
		}
	}

	if rows == 0 {
		report.Check(crCandAppDesc009, "propertySelector.matchExpressions", "operator", "ContainsAll or ContainsAny on arrays of objects")
		report.Mark(statusNA, "-", "No property selector refers to an array of objects.")
	}
}

// validateExtensionName writes one row each for MARGO-APP-EXT-003, -004 and
// -005 on the name of a specification extension (x-<unique-name>-extensions).
func validateExtensionName(
	report *ValidationReport,
	key string,
) {
	unique, wellFormed := strings.CutSuffix(strings.TrimPrefix(key, extensionPrefix), "-extensions")
	wellFormed = wellFormed && strings.HasPrefix(key, extensionPrefix)

	report.Check(crExt003, key, "string", "x-<unique-name>-extensions, unique-name [a-z][a-z0-9-]*")

	if wellFormed && extensionUniqueOK.MatchString(unique) {
		report.Pass(unique, "The unique-name matches [a-z][a-z0-9-]*.")
	} else {
		report.Fail(key, "The extension name MUST be x-<unique-name>-extensions with a unique-name matching [a-z][a-z0-9-]*.")
	}

	report.Check(crExt004, key, "string", "unique-name starts with a lowercase letter")

	if unique != "" && unique[0] >= 'a' && unique[0] <= 'z' {
		report.Pass(unique, "The unique-name starts with a lowercase letter.")
	} else {
		report.Fail(orMissing(unique), "The unique-name MUST start with a lowercase letter.")
	}

	report.Check(crExt005, key, "string", "unique-name has no spaces or special characters")

	if noSpecialChars.MatchString(unique) {
		report.Pass(unique, "The unique-name has no spaces or special characters.")
	} else {
		report.Fail(unique, "The unique-name MUST NOT contain spaces or special characters.")
	}
}
