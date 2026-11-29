package prompts

import (
	"fmt"
	"strings"
)

// FuzzStatus is what the attack prompt tells the model about the harness-side
// fuzzer of the task: which generator profiles it has drained, how many of
// those inputs the target survived, and what it proved. It is a snapshot
// taken when the prompt is built.
type FuzzStatus struct {
	// Running is true while the fuzzer is still drawing inputs for the task.
	Running bool
	// Profiles in the fuzzer's order.
	Profiles []FuzzProfile
	// TaskProofs counts the task's wrong solutions the fuzzer has proven so
	// far, whichever they are.
	TaskProofs int
	// RefFailures counts generated inputs on which the author's solution
	// itself failed, which sent the spec back to synthesis.
	RefFailures int
}

// FuzzProfile is one generator profile as seen by one target.
type FuzzProfile struct {
	Name string
	// Tried counts inputs of this profile the reference accepted.
	Tried int
	// Survived counts those on which this target agreed with the reference.
	Survived int
	// Skipped is non-empty when the profile was abandoned, with the reason.
	Skipped string
}

// Total counts every reference-accepted input across profiles.
func (f *FuzzStatus) Total() (tried, survived int) {
	for _, p := range f.Profiles {
		tried += p.Tried
		survived += p.Survived
	}
	return
}

// fuzzSection renders the fuzzer status for the attack prompt. Empty when no
// fuzzer ran for the task, so prompts of a run without one are unchanged.
func fuzzSection(fz *FuzzStatus) string {
	if fz == nil || len(fz.Profiles) == 0 {
		return ""
	}
	tried, survived := fz.Total()
	var b strings.Builder
	b.WriteString("## Fuzzer status\n")
	state := "has finished"
	if fz.Running {
		state = "is still running in the background"
	}
	fmt.Fprintf(&b, "A harness-side fuzzer %s on this task. It draws inputs from the task's one C++ spec (./spec and spec.cpp in your directory, profiles below), validates them and runs them through the same gate as your inputs, against every wrong solution of the task. So far it produced %d valid inputs; this target answered exactly like the reference on %d of them", state, tried, survived)
	if fz.TaskProofs > 0 {
		fmt.Fprintf(&b, "; it proved %d other solution(s) of this task", fz.TaskProofs)
	}
	b.WriteString(".\n\n")
	b.WriteString("| profile | inputs tried | target agreed with reference |\n|---|---|---|\n")
	for _, p := range fz.Profiles {
		note := ""
		if p.Skipped != "" {
			note = " (skipped: " + oneLine(p.Skipped, 80) + ")"
		}
		fmt.Fprintf(&b, "| %s | %d | %d%s |\n", p.Name, p.Tried, p.Survived, note)
	}
	b.WriteString("\nWhat this means for you: random and small inputs of these shapes have already been tried, so do not write a brute-force loop that samples random inputs and diffs ./correct.sh against ./target.sh: the fuzzer does that token-free. Spend your turns on what it cannot find: the exact branch the bug sits in, a size or value at the limit, a 32-bit overflow, a worst case for the time limit, a shape the profiles do not cover. Reason from the target's source to one specific input.\n\n")
	if fz.RefFailures > 0 {
		fmt.Fprintf(&b, "Note: on %d generated input(s) the author's solution itself failed, which means the spec's generator broke a promise of the statement; those inputs were discarded.\n\n", fz.RefFailures)
	}
	return b.String()
}
