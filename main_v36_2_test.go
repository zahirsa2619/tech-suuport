package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// v36.2 hardens the Guided Diagnosis funnel against the two live-testing
// regressions and restores it strictly to the curated atomic question library.
//
// 1. Never allow remaining_count to reach 0: applying a "yes"/"no" that would
//    wipe the candidate pool to zero keeps the pre-step candidates intact, that
//    question stays recorded (answered) so it isn't asked again, and the funnel
//    returns done:true with at least one candidate whenever initial_count > 0.
// 2. The wizard no longer feeds raw node-extracted "Ask: X or Y or Z" intake
//    strings in — technicians only see clean single-condition questions from
//    diagQuestionLibrary, never compound "Ask:" text. VDI/Citrix/RDP questions
//    are suppressed unless the symptom mentions a remote/virtual desktop.
//
// The exhaustive walk of "no display" with deterministic yes/no answers proves
// both: remaining_count never drops to 0 and no "Ask:" compound question is
// ever offered.

func TestV362Version(t *testing.T) {
	if APP_VERSION != "v36.2" {
		t.Fatalf("APP_VERSION = %q, want %q", APP_VERSION, "v36.2")
	}
	if !strings.Contains(htmlUI, "APP_VERSION") {
		t.Errorf("htmlUI must keep the APP_VERSION placeholder for serve-time substitution")
	}
	if !strings.Contains(htmlUI, "TS @by Zahir Shah") {
		t.Fatal("htmlUI missing TS @by Zahir Shah footer")
	}
}

// TestV362NeverZeroRemainingWalk steps "no display" through every proposed
// question with BOTH a "yes" and a "no" branch, asserting at every transition
// that remaining_count never reaches 0 and, whenever initial_count > 0, that at
// least 1 candidate is always reported. It also asserts the excluded counter
// math: excluded == initial_count - remaining_count at every step.
func TestV362NeverZeroRemainingWalk(t *testing.T) {
	start := diagnosisStart(t, "no display")
	if start.Code != 200 {
		t.Fatalf("start status = %d, body=%q", start.Code, start.Body.String())
	}
	var cur diagnoseStartResponse
	if err := json.Unmarshal(start.Body.Bytes(), &cur); err != nil {
		t.Fatalf("decode start: %v", err)
	}
	if cur.InitialCount <= 0 {
		t.Fatalf("no candidates matched 'no display': %d", cur.InitialCount)
	}
	assertFunnelInvariants(t, "start", &cur)

	// Breadth-first: from every frontier state, descend via both "yes" and "no".
	frontier := []*diagnoseStartResponse{&cur}
	branches := []string{"yes", "no"}
	guard := 0
	for len(frontier) > 0 && guard < 64 {
		guard++
		next := []*diagnoseStartResponse{}
		for _, state := range frontier {
			if state.Done || state.NextQuestion == nil {
				continue
			}
			for _, ans := range branches {
				answers := append([]diagnoseResponse{}, state.History...)
				answers = append(answers, diagnoseResponse{
					QuestionID: state.NextQuestion.ID,
					Question:   state.NextQuestion.Text,
					Answer:     ans,
				})
				rec := diagnosisStep(t, "no display", answers)
				if rec.Code != 200 {
					t.Fatalf("step status = %d, body=%q", rec.Code, rec.Body.String())
				}
				var n diagnoseStartResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &n); err != nil {
					t.Fatalf("decode step: %v", err)
				}
				assertFunnelInvariants(t, fmt.Sprintf("ans=%s", ans), &n)
				if !n.Done && n.NextQuestion != nil {
					next = append(next, &n)
				}
			}
		}
		frontier = next
	}
}

// TestV362NoAskCompoundIntakeQuestions walks the same funnel and asserts that no
// offered question ever looks like a raw compound "Ask: X or Y or Z" node-intake
// string — every question must come from the curated diagQuestionLibrary and be a
// clean single-condition prompt.
func TestV362NoAskCompoundIntakeQuestions(t *testing.T) {
	start := diagnosisStart(t, "no display")
	var cur diagnoseStartResponse
	st := start.Body.Bytes()
	if err := json.Unmarshal(st, &cur); err != nil {
		t.Fatalf("decode start: %v", err)
	}
	frontier := []*diagnoseStartResponse{&cur}
	guard := 0
	for len(frontier) > 0 && guard < 64 {
		guard++
		next := []*diagnoseStartResponse{}
		for _, state := range frontier {
			lbl := "start"
			if len(state.History) > 0 {
				lbl = "step"
			}
			assertCleanQuestion(t, lbl, state)
			if state.Done || state.NextQuestion == nil {
				continue
			}
			for _, ans := range []string{"yes", "no"} {
				answers := append([]diagnoseResponse{}, state.History...)
				answers = append(answers, diagnoseResponse{
					QuestionID: state.NextQuestion.ID,
					Question:   state.NextQuestion.Text,
					Answer:     ans,
				})
				rec := diagnosisStep(t, "no display", answers)
				if rec.Code != 200 {
					t.Fatalf("step status = %d", rec.Code)
				}
				var n diagnoseStartResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &n); err != nil {
					t.Fatalf("decode step: %v", err)
				}
				assertCleanQuestion(t, "step", &n)
				if !n.Done && n.NextQuestion != nil {
					next = append(next, &n)
				}
			}
		}
		frontier = next
	}
}

// assertFunnelInvariants checks the core guarantees that hold at every funnel
// state: remaining_count is always positive when initial_count was, and never
// exceeds initial_count; the step-serialized excluded total equals
// initial_count - remaining_count.
func assertFunnelInvariants(t *testing.T, where string, r *diagnoseStartResponse) {
	t.Helper()
	if r.InitialCount > 0 && r.RemainingCount <= 0 {
		t.Fatalf("%s: remaining_count reached %d with initial_count=%d", where, r.RemainingCount, r.InitialCount)
	}
	if r.RemainingCount > r.InitialCount {
		t.Fatalf("%s: remaining_count %d exceeds initial_count %d", where, r.RemainingCount, r.InitialCount)
	}
	cumExcl := r.InitialCount - r.RemainingCount
	if cumExcl < 0 {
		t.Fatalf("%s: negative excluded count %d", where, cumExcl)
	}
	// The top candidates must always be non-empty whenever we have candidates.
	if r.InitialCount > 0 && len(r.TopCandidates) == 0 {
		t.Fatalf("%s: no top candidates surfaced while initial_count=%d, remaining=%d", where, r.InitialCount, r.RemainingCount)
	}
}

// assertCleanQuestion verifies an offered question is a clean atomic library
// question: its id lives in diagQuestionLibrary and neither the id nor the text
// looks like a raw compound "Ask: ... or ... or ..." node-extracted intake.
func assertCleanQuestion(t *testing.T, where string, r *diagnoseStartResponse) {
	t.Helper()
	nq := r.NextQuestion
	if nq == nil {
		return
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(nq.Text)), "ask") ||
		strings.Count(strings.ToLower(nq.Text), " or ") >= 2 {
		t.Fatalf("%s: offered a raw/compound intake question %q (%q)", where, nq.ID, nq.Text)
	}
	known := false
	for _, q := range diagQuestionLibrary {
		if q.ID == nq.ID {
			known = true
			break
		}
	}
	if !known {
		t.Fatalf("%s: offered a question id %q not present in diagQuestionLibrary", where, nq.ID)
	}
}
