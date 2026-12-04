package refrules

import (
	"fmt"
	"regexp"
	"strings"
)

// Variant is one accepted form of a commit message's first line, as the
// Java githost's CommitMessageVariants. The order is the classification
// order: the first that matches counts.
type Variant struct {
	Name    string
	Form    string
	Example string
	accepts func(firstLine string, parents int) bool
}

const idPattern = `[A-Za-z0-9][A-Za-z0-9-]*-[0-9]{1,18}`

var subjectPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_/.-]*\((` + idPattern + `(?:, *` + idPattern + `)*)\)!?: \S.*$`)

func matching(expr string) func(string, int) bool {
	re := regexp.MustCompile(expr)
	return func(first string, _ int) bool { return re.MatchString(first) }
}

// Variants are the accepted forms, in order.
var Variants = []Variant{
	{"MERGE", "any commit with two or more parents, whatever its message", "Merge branch 'feature' into main",
		func(_ string, parents int) bool { return parents >= 2 }},
	{"BUMP", "bump(<group>): <n> dependencies", "bump(targeted): 3 dependencies",
		matching(`^bump\([0-9A-Za-z._-]+\): [0-9]+ dependencies$`)},
	{"RELEASE", "release(<version>): message", "release(2026.1104.22323): stamp the version",
		matching(`^release\([0-9]+\.[0-9]+\.[0-9]+\): .+$`)},
	{"PLATFORM", "chore(platform): message", "chore(platform): initialize the repository template skeleton",
		matching(`^chore\(platform\): \S.*$`)},
	{"SUBJECT", "term(<project>-<n>): message, or term(<project>-<n>, <project>-<n>): message",
		"feat(qits-1337): refuse malformed commit subjects",
		func(first string, _ int) bool { return subjectPattern.MatchString(first) }},
}

// Classify returns the name of the first variant that accepts message with
// parents parents, or "" when none does.
func Classify(message string, parents int) string {
	first := FirstLine(message)
	for _, v := range Variants {
		if v.accepts(first, parents) {
			return v.Name
		}
	}
	return ""
}

// Complies reports whether message has an accepted form.
func Complies(message string, parents int) bool { return Classify(message, parents) != "" }

// FirstLine is the message up to its first newline.
func FirstLine(message string) string {
	if i := strings.IndexByte(message, '\n'); i >= 0 {
		return message[:i]
	}
	return message
}

// AcceptedForms lists every form with its example, for a refusal.
func AcceptedForms() []string {
	lines := []string{"Accepted forms of a commit message's first line (the first that matches counts):"}
	for _, v := range Variants {
		lines = append(lines, "  "+v.Name+": "+v.Form, "    for example: "+v.Example)
	}
	return append(lines, "In SUBJECT, <project>-<n> is the qualified id of the ticket, epic or task"+
		" the work belongs to, as shown in its dispatch prompt and by `qits work`. Several ids"+
		" may be given, separated by a comma and an optional space, when a commit belongs to"+
		" more than one.")
}

// The commit message check's limits and refusals.
const (
	WalkCap          = 10_000
	ListedCommits    = 10
	MessageRejection = "commit message matches no accepted form; see the remote: lines for the forms"
)

// CapRejection is the refusal for a push with more new commits than WalkCap.
var CapRejection = fmt.Sprintf("push brings more than %d new commits; commit messages not checked", WalkCap)

// Offender is a commit whose message has no accepted form.
type Offender struct {
	SHA     string
	Subject string
}

// Explanation is what the pusher reads on the remote: lines when the check
// refuses a push.
func Explanation(offenders []Offender, capExceeded bool) []string {
	lines := []string{""}
	if capExceeded {
		lines = append(lines, fmt.Sprintf("qits-githost: this push brings more than %d commits new to this repository,"+
			" so their messages were not checked and the push is refused. Push in smaller pieces.", WalkCap))
	} else {
		lines = append(lines, "qits-githost: every commit this host accepts must have a message in one of the forms"+
			" below. These commits do not:")
		for _, o := range offenders[:min(ListedCommits, len(offenders))] {
			lines = append(lines, "  "+o.SHA[:10]+"  "+o.Subject)
		}
		if len(offenders) > ListedCommits {
			lines = append(lines, fmt.Sprintf("  ... and %d more", len(offenders)-ListedCommits))
		}
	}
	lines = append(lines, "")
	lines = append(lines, AcceptedForms()...)
	return append(lines,
		"A merge's own message is accepted, but the commits it brings in are checked. Rewrite a"+
			" message with `git commit --amend` (the last commit) or `git rebase -i` (older"+
			" ones), then push again.",
		"")
}
