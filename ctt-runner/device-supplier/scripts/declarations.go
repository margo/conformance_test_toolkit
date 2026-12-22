package main

// Declared requirements and requirements not yet tested. Same rules and
// wording as declarationSections in ctt-runner/wfm-supplier/scripts/run_wfm_scenarios.js;
// change both together.
//
// The requirements the CTT does not test are listed in
// test-suites/device-supplier/declarations.json:
//   kind declared / conditional / optional: no automated check is possible, so
//     the device supplier declares them in a sheet in the cert folder
//     (device-declarations.csv): "yes" / "no", "not-applicable" for a
//     conditional requirement whose feature the device does not use,
//     "supported" / "not-supported" for an optional one, and a short evidence note;
//   kind planned: an automated check is possible but not built yet;
//   kind not-applicable: not a requirement on the device of its own.
// The runner creates the sheet when it is missing. The CTT CLI asks the person
// running the CTT to confirm the declarations and passes the answer in
// CTT_DECLARATIONS_CONFIRMED (yes / no) and CTT_DECLARATIONS_CONFIRMED_AT.
// A declaration is never a PASS and does not change the result line.

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const declarationSheetName = "device-declarations.csv"

// declarationCertDir is the cert folder the report reads the sheet from (relative
// to ctt-runner/device-supplier, where the CLI runs the runner).
var declarationCertDir = "certs"

var declarationAnswerKinds = map[string][]string{
	"declared":    {"yes", "no"},
	"conditional": {"yes", "no", "not-applicable"},
	"optional":    {"supported", "not-supported"},
}

type declarationReq struct {
	ID          string `json:"id"`
	Strength    string `json:"strength"`
	Kind        string `json:"kind"`
	Requirement string `json:"requirement"`
	Note        string `json:"note"`
	Check       string `json:"check"`
	Needs       string `json:"needs"`
	BelongsTo   string `json:"belongsTo"`
	Answer      string `json:"answer"`
	Evidence    string `json:"evidence"`
}

type declarationSheet struct {
	file    string
	answers map[string][2]string // id -> answer, evidence
	note    string
	created bool
}

type declarationResult struct {
	declared, planned, notApplicable []declarationReq
	count                            map[string]int
	sheet                            declarationSheet
	unknown, alsoTested              []string
}

// loadDeclarationList finds the list next to the test suites: relative to the
// working directory (ctt-runner/device-supplier) or to the runner binary (bin/).
func loadDeclarationList() []declarationReq {
	rel := filepath.Join("test-suites", "device-supplier", "declarations.json")
	candidates := []string{filepath.Join("..", "..", rel)}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "..", "..", "..", rel))
	}
	for _, c := range candidates {
		data, err := os.ReadFile(c)
		if err != nil {
			continue
		}
		var doc struct {
			Requirements []declarationReq `json:"requirements"`
		}
		if json.Unmarshal(data, &doc) != nil {
			return nil
		}
		var list []declarationReq
		for _, r := range doc.Requirements {
			if r.ID != "" {
				list = append(list, r)
			}
		}
		return list
	}
	return nil
}

// readDeclarationSheet reads the supplier's sheet, or creates it from the list
// when it is missing. Comma- and semicolon-separated sheets are both read
// (spreadsheets in some locales save with ";").
func readDeclarationSheet(dir string, declared []declarationReq) declarationSheet {
	sheet := declarationSheet{file: filepath.Join(dir, declarationSheetName), answers: map[string][2]string{}}
	if abs, err := filepath.Abs(sheet.file); err == nil {
		sheet.file = abs // shown to the supplier in the CLI and the report
	}
	data, err := os.ReadFile(sheet.file)
	if os.IsNotExist(err) {
		var buf bytes.Buffer
		buf.WriteString("\uFEFF")
		w := csv.NewWriter(&buf)
		w.UseCRLF = true
		_ = w.Write([]string{"id", "strength", "kind", "allowed answers", "requirement", "applies when / note", "answer", "evidence"})
		for _, r := range declared {
			_ = w.Write([]string{r.ID, r.Strength, r.Kind, strings.Join(declarationAnswerKinds[r.Kind], " / "), r.Requirement, r.Note, "", ""})
		}
		w.Flush()
		if err := os.WriteFile(sheet.file, buf.Bytes(), 0644); err != nil {
			sheet.note = fmt.Sprintf("The declaration sheet could not be created (%v).", err)
		} else {
			sheet.created = true
		}
		return sheet
	}
	if err != nil {
		sheet.note = fmt.Sprintf("The declaration sheet could not be read (%v), so every declaration is reported as not answered.", err)
		return sheet
	}
	text := strings.TrimPrefix(string(data), "\uFEFF")
	first := strings.SplitN(text, "\n", 2)[0]
	r := csv.NewReader(strings.NewReader(text))
	if strings.Count(first, ";") > strings.Count(first, ",") {
		r.Comma = ';'
	}
	r.LazyQuotes = true
	r.FieldsPerRecord = -1
	rows, err := r.ReadAll()
	if err != nil {
		sheet.note = fmt.Sprintf("The declaration sheet could not be read (%v), so every declaration is reported as not answered.", err)
		return sheet
	}
	if len(rows) == 0 {
		sheet.note = "The declaration sheet is empty, so every declaration is reported as not answered."
		return sheet
	}
	col := map[string]int{}
	for i, h := range rows[0] {
		col[strings.ToLower(strings.TrimSpace(h))] = i
	}
	ci, okID := col["id"]
	ca, okAnswer := col["answer"]
	ce, okEvidence := col["evidence"]
	if !okID || !okAnswer {
		sheet.note = `The declaration sheet has no "id" and "answer" columns, so every declaration is reported as not answered.`
		return sheet
	}
	cell := func(row []string, i int) string {
		if i < len(row) {
			return row[i]
		}
		return ""
	}
	for _, row := range rows[1:] {
		id := strings.TrimSpace(cell(row, ci))
		if id == "" {
			continue
		}
		evidence := ""
		if okEvidence {
			evidence = cell(row, ce)
		}
		sheet.answers[id] = [2]string{cell(row, ca), evidence}
	}
	return sheet
}

// declarationStatus returns the declared rows with the supplier's answers, the
// planned and not-applicable rows, and the answer counts. A requirement that a
// step of this run judges is reported as tested only.
func declarationStatus(dir string, tested map[string]bool) *declarationResult {
	list := loadDeclarationList()
	if list == nil {
		return nil
	}
	res := &declarationResult{count: map[string]int{"yes": 0, "no": 0, "not-applicable": 0, "supported": 0, "not-supported": 0, "": 0}}
	declaredIDs := map[string]bool{}
	var declaredReqs []declarationReq
	for _, r := range list {
		if _, ok := declarationAnswerKinds[r.Kind]; ok {
			declaredIDs[r.ID] = true
		}
		if tested[r.ID] {
			res.alsoTested = append(res.alsoTested, r.ID)
			continue
		}
		switch {
		case declarationAnswerKinds[r.Kind] != nil:
			declaredReqs = append(declaredReqs, r)
		case r.Kind == "planned":
			res.planned = append(res.planned, r)
		case r.Kind == "not-applicable":
			res.notApplicable = append(res.notApplicable, r)
		}
	}
	res.sheet = readDeclarationSheet(dir, declaredReqs)
	for _, r := range declaredReqs {
		given := res.sheet.answers[r.ID]
		raw := strings.ToLower(strings.TrimSpace(given[0]))
		allowed := declarationAnswerKinds[r.Kind]
		r.Answer = ""
		for _, a := range allowed {
			if raw == a {
				r.Answer = raw
			}
		}
		r.Evidence = strings.TrimSpace(given[1])
		if raw != "" && r.Answer == "" {
			invalid := fmt.Sprintf("invalid answer %q (expected %s)", strings.TrimSpace(given[0]), strings.Join(allowed, ", "))
			if r.Evidence != "" {
				r.Evidence += "; " + invalid
			} else {
				r.Evidence = invalid
			}
		}
		res.count[r.Answer]++
		res.declared = append(res.declared, r)
	}
	for id := range res.sheet.answers {
		if !declaredIDs[id] {
			res.unknown = append(res.unknown, id)
		}
	}
	return res
}

// printDeclarationSummary is the --declarations-summary mode for the CTT CLI.
func printDeclarationSummary(dir string) {
	res := declarationStatus(dir, map[string]bool{})
	total, notAnswered, no, sheet, created := 0, 0, 0, "", "no"
	if res != nil {
		total, notAnswered, no, sheet = len(res.declared), res.count[""], res.count["no"], res.sheet.file
		if res.sheet.created {
			created = "yes"
		}
	}
	fmt.Printf("DECLARED=%d\nANSWERED=%d\nANSWERED_NO=%d\nNOT_ANSWERED=%d\nSHEET=%s\nCREATED=%s\n",
		total, total-notAnswered, no, notAnswered, sheet, created)
}

func declarationConfirmation() (state, word, text string) {
	value := strings.ToLower(strings.TrimSpace(os.Getenv("CTT_DECLARATIONS_CONFIRMED")))
	when := ""
	if at := strings.TrimSpace(os.Getenv("CTT_DECLARATIONS_CONFIRMED_AT")); at != "" {
		when = " (" + at + ")"
	}
	switch value {
	case "yes":
		return "pass", "CONFIRMED", "The person running the CTT confirmed that the declarations are accurate for the device under test" + when + "."
	case "no":
		return "fail", "NOT CONFIRMED", "The person running the CTT did not confirm the declarations" + when + "."
	}
	return "skip", "NOT ASKED", "Confirmation was not asked (no declaration answered yet, or the run was not started from the CTT CLI)."
}

// declarationConsoleLine is printed after the report is saved.
var declarationConsoleLine string

// runJudgesRealDevice is set by main when a scenario of the run has observe
// steps. Self-check groups (the CTT's own device client) get no declaration sections.
var runJudgesRealDevice bool

// declarationSectionsHTML renders Declared Requirements, Not Yet Tested and
// Not Applicable to a Device, placed after Requirements Coverage.
func declarationSectionsHTML(tested map[string]bool) string {
	if !runJudgesRealDevice {
		return ""
	}
	res := declarationStatus(declarationCertDir, tested)
	if res == nil {
		return ""
	}
	if len(res.unknown) > 0 {
		fmt.Printf("  ⚠ %s answers requirement(s) that are not declared requirements (ignored): %s\n", res.sheet.file, strings.Join(res.unknown, ", "))
	}
	if len(res.alsoTested) > 0 {
		fmt.Printf("  ⚠ declarations.json lists requirement(s) that this run tests; reported as tested only: %s\n", strings.Join(res.alsoTested, ", "))
	}
	cstate, cword, ctext := declarationConfirmation()
	c := res.count
	answered := len(res.declared) - c[""]
	declarationConsoleLine = fmt.Sprintf(" Declared requirements: %d of %d answered by the supplier", answered, len(res.declared))
	if c["no"] > 0 {
		declarationConsoleLine += fmt.Sprintf(" (%d answered no)", c["no"])
	}
	declarationConsoleLine += fmt.Sprintf(", %s · %d not yet tested · %d not applicable to a device", strings.ToLower(cword), len(res.planned), len(res.notApplicable))
	if res.sheet.created {
		declarationConsoleLine += "\n Declaration sheet created for the device supplier: " + res.sheet.file
	}
	answerWord := map[string]string{"yes": "YES", "no": "NO", "not-applicable": "NOT APPLICABLE", "supported": "SUPPORTED", "not-supported": "NOT SUPPORTED", "": "NOT ANSWERED"}
	kindWord := map[string]string{"declared": "Declared", "conditional": "Conditional", "optional": "Optional"}
	answerState := func(a string) string {
		switch a {
		case "yes", "supported":
			return "pass"
		case "no":
			return "fail"
		}
		return "skip"
	}
	sheetNote := res.sheet.note
	if sheetNote == "" && res.sheet.created {
		sheetNote = fmt.Sprintf(`No declaration sheet was found, so one was created for the device supplier: %s. Fill in the "answer" and "evidence" columns and run the group again.`, res.sheet.file)
	} else if sheetNote == "" && c[""] == len(res.declared) {
		sheetNote = "No declaration is answered in " + res.sheet.file + "."
	}

	var b strings.Builder
	if len(res.declared) > 0 {
		fmt.Fprintf(&b, `
  <h2>Declared Requirements</h2>
  <div class="meta">These requirements cannot be checked by an automated test. The device supplier declares them; a declaration is not a test result.<br>
    %d declared: %d yes &nbsp;|&nbsp; %d no &nbsp;|&nbsp; %d not applicable &nbsp;|&nbsp; %d supported &nbsp;|&nbsp; %d not supported &nbsp;|&nbsp; %d not answered<br>
    Confirmation: <span class="%s">%s</span> &nbsp;—&nbsp; %s`,
			len(res.declared), c["yes"], c["no"], c["not-applicable"], c["supported"], c["not-supported"], c[""], cstate, cword, htmlEscape(ctext))
		if sheetNote != "" {
			b.WriteString("<br>" + htmlEscape(sheetNote))
		}
		b.WriteString(`</div>
  <table class="decl">
    <colgroup><col style="width:17%"><col style="width:10.5%"><col style="width:38.5%"><col style="width:8%"><col style="width:10%"><col style="width:16%"></colgroup>
    <thead><tr><th>Requirement ID</th><th>Strength</th><th>Requirement</th><th>Kind</th><th>Supplier answer</th><th>Evidence</th></tr></thead>
    <tbody>
`)
		for _, r := range res.declared {
			s := answerState(r.Answer)
			fmt.Fprintf(&b, "    <tr class=\"%s\"><td class=\"id\">%s</td><td class=\"strength\">%s</td><td>%s</td><td>%s</td><td class=\"%s\">%s</td><td>%s</td></tr>\n",
				s, htmlEscape(r.ID), htmlEscape(r.Strength), htmlEscape(r.Requirement), htmlEscape(kindWord[r.Kind]), s, answerWord[r.Answer], htmlEscape(r.Evidence))
		}
		b.WriteString("    </tbody>\n  </table>\n")
	}
	if len(res.planned) > 0 {
		b.WriteString(`
  <h2>Not Yet Tested</h2>
  <div class="meta">An automated check is possible for these requirements but is not part of this CTT version yet. They are neither tested nor declared. The last column names the setup the check needs.</div>
  <table class="decl">
    <colgroup><col style="width:17%"><col style="width:10.5%"><col style="width:30%"><col style="width:28.5%"><col style="width:14%"></colgroup>
    <thead><tr><th>Requirement ID</th><th>Strength</th><th>Requirement</th><th>Planned check</th><th>Setup needed</th></tr></thead>
    <tbody>
`)
		for _, r := range res.planned {
			fmt.Fprintf(&b, "    <tr><td class=\"id\">%s</td><td class=\"strength\">%s</td><td>%s</td><td>%s</td><td>%s</td></tr>\n",
				htmlEscape(r.ID), htmlEscape(r.Strength), htmlEscape(r.Requirement), htmlEscape(r.Check), htmlEscape(r.Needs))
		}
		b.WriteString("    </tbody>\n  </table>\n")
	}
	if len(res.notApplicable) > 0 {
		b.WriteString(`
  <h2>Not Applicable to a Device</h2>
  <div class="meta">These requirements are listed in the device supplier requirements but are not a requirement on the device of their own, or belong to another party. They are neither tested nor declared.</div>
  <table class="decl">
    <colgroup><col style="width:17%"><col style="width:58%"><col style="width:25%"></colgroup>
    <thead><tr><th>Requirement ID</th><th>Requirement</th><th>Belongs to</th></tr></thead>
    <tbody>
`)
		for _, r := range res.notApplicable {
			fmt.Fprintf(&b, "    <tr><td class=\"id\">%s</td><td>%s</td><td>%s</td></tr>\n", htmlEscape(r.ID), htmlEscape(r.Requirement), htmlEscape(r.BelongsTo))
		}
		b.WriteString("    </tbody>\n  </table>\n")
	}
	return b.String()
}
