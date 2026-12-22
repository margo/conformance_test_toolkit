package main

// Operator steps: the person running the CTT changes a setting on the device
// that the device does not report to the WFM (a downtime window, the polling
// interval period, its WFM allow list). The runner asks them to confirm the
// change, or to say that the device has no such setting.
//   - Enter: the change is made; observation starts now.
//   - n: the device has no such setting. The scenario's checks FAIL
//     (if_missing "fail", for a setting the specification requires) or are
//     NOT RUN (if_missing "skip").
//   - No answer within the timeout, or no terminal: the scenario is NOT RUN.

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// OperatorSpec is a step's operator field.
type OperatorSpec struct {
	Instruct       string `json:"instruct"`                  // the change to make on the device
	Setting        string `json:"setting"`                   // the setting it needs, e.g. "downtime setting"
	IfMissing      string `json:"if_missing,omitempty"`      // "fail" (default) or "skip" when the device has no such setting
	MissingReason  string `json:"missing_reason,omitempty"`  // shown with the scenario's checks then
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"` // how long to wait for the answer (default 180)
}

const failScenarioKey = "_failScenario"

var (
	operatorOnce  sync.Once
	operatorLines chan string
)

// operatorInput reads the terminal line by line, once for the whole run.
func operatorInput() <-chan string {
	operatorOnce.Do(func() {
		operatorLines = make(chan string, 8)
		go func() {
			sc := bufio.NewScanner(os.Stdin)
			for sc.Scan() {
				operatorLines <- sc.Text()
			}
			close(operatorLines)
		}()
	})
	return operatorLines
}

func runOperator(step TestStep, ctx *TestContext) TestResult {
	spec := step.Operator
	result := TestResult{StepID: step.ID, StepName: step.Name, Method: "OPERATOR", Timestamp: time.Now().UTC().Format(time.RFC3339)}
	if reason, _ := ctx.Data[skipScenarioKey].(string); reason != "" {
		result.Status, result.Reason = "skip", "not applicable: "+reason
		return result
	}
	skipScenario := func(reason string) TestResult {
		ctx.Data[skipScenarioKey] = reason
		result.Status, result.Reason = "skip", "not applicable: "+reason
		return result
	}
	if !stdinIsTerminal() {
		return skipScenario("no operator at a terminal to make the change on the device")
	}
	timeout := time.Duration(spec.TimeoutSeconds) * time.Second
	if timeout == 0 {
		timeout = 180 * time.Second
	}
	lines := operatorInput()
	for drained := false; !drained; { // an answer typed after an earlier prompt timed out
		select {
		case _, open := <-lines:
			drained = !open // input ended: answered below
		default:
			drained = true
		}
	}
	fmt.Printf("    👉 %s\n", spec.Instruct)
	fmt.Printf("    Press Enter when it is set, or type n and Enter if the device has no %s (no answer in %s = NOT RUN): ", spec.Setting, spoken(timeout))
	select {
	case line, ok := <-lines:
		if !ok {
			fmt.Println()
			return skipScenario("no operator at a terminal to make the change on the device")
		}
		if a := strings.ToLower(strings.TrimSpace(line)); a == "n" || a == "no" {
			reason := firstNonEmpty(spec.MissingReason, "the operator reports that the device has no "+spec.Setting)
			if spec.IfMissing == "skip" {
				return skipScenario(reason)
			}
			ctx.Data[failScenarioKey] = reason
			result.Status, result.Reason = "skip", "the operator reports that the device has no "+spec.Setting
			return result
		}
		markJournal(ctx)
		result.Status, result.Reason = "pass", "the operator confirmed the change"
		return result
	case <-time.After(timeout):
		fmt.Println()
		return skipScenario("the operator did not confirm the change within " + spoken(timeout))
	}
}

// failedScenario: once the operator reports that the device lacks a setting
// the specification requires, the scenario's checks FAIL with that reason and
// its other steps are not run.
func failedScenario(step TestStep, ctx *TestContext) (TestResult, bool) {
	reason, _ := ctx.Data[failScenarioKey].(string)
	if reason == "" {
		return TestResult{}, false
	}
	r := TestResult{StepID: step.ID, StepName: step.Name, Method: step.Method, Endpoint: step.Endpoint, Timestamp: time.Now().UTC().Format(time.RFC3339)}
	if step.Observe != nil {
		r.Method = "OBSERVE"
	}
	if len(step.CRIds) > 0 {
		r.Status, r.Reason = "fail", reason
	} else {
		r.Status, r.Reason = "skip", "not applicable: "+reason
	}
	return r, true
}

// spoken: "3 minutes", "1 minute" or "20 seconds".
func spoken(d time.Duration) string {
	if s := int(d.Seconds()); s%60 != 0 {
		return fmt.Sprintf("%d seconds", s)
	}
	if m := int(d.Minutes()); m != 1 {
		return fmt.Sprintf("%d minutes", m)
	}
	return "1 minute"
}
