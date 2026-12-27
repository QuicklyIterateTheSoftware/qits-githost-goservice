// Package hooks runs the ref rules inside git's receive hooks.
//
// git http-backend runs git receive-pack, which runs the hooks in the
// directory core.hooksPath names. Each hook there is a two-line script that
// execs this service's own binary as `<binary> hook <name>`. The HTTP handler
// that started http-backend decides everything that needs the credential
// before git starts and hands it down in the environment (Env*); the hooks
// read nothing else.
//
//   - pre-receive refuses the whole push when a ref is outside the
//     credential's scope, when an agent deletes the branch of a ticket or an
//     epic, or when a new commit's message has no accepted form. The default branch's seatbelt refuses single refs, which a
//     pre-receive hook cannot do, so it writes those refusals to the push's
//     state directory instead and accepts the push.
//   - update refuses each ref the pre-receive hook wrote down.
//   - post-receive writes every ref that moved to the state directory, which
//     the HTTP handler reads after http-backend ends to announce the push.
//
// A hook that refuses writes that to the state directory too, for the HTTP
// handler to log (Refused). It is written after the decision and its failure
// is ignored: the exit code never depends on it.
package hooks

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
)

// The environment the HTTP handler hands to the hooks.
const (
	// EnvBin is the binary the hook scripts exec.
	EnvBin = "QITS_GITHOST_HOOK_BIN"
	// EnvState is this push's own scratch directory.
	EnvState = "QITS_GITHOST_PUSH_STATE"
	// EnvScope is the credential's refrules.Scope as JSON.
	EnvScope = "QITS_GITHOST_PUSH_SCOPE"
	// EnvProtectedRef is the ref the seatbelt protects, empty for none.
	EnvProtectedRef = "QITS_GITHOST_PROTECTED_REF"
	// EnvRepository is the repository's name as the push used it, empty for
	// none.
	EnvRepository = "QITS_GITHOST_PUSH_REPOSITORY"
	// EnvPushToken is the configured -o qits.token= value.
	EnvPushToken = "QITS_GITHOST_PUSH_TOKEN"
)

// The files a push's state directory holds.
const (
	rejectFile = "rejected.json"
	// ReceivedFile lists every ref that moved: "<old> <new> <ref>" lines.
	ReceivedFile = "received"
	// refusedFile holds what the hooks refused, one JSON Refusal per line.
	refusedFile = "refused"
)

// The rules a Refusal names.
const (
	RuleScope         = "scope"
	RuleDeletion      = "branch deletion"
	RuleProtectedRef  = "protected ref"
	RuleCommitMessage = "commit message"
	// RuleNoVerdict and RuleHookFailed are this host's own trouble.
	RuleNoVerdict  = "no verdict"
	RuleHookFailed = "hook failed"
)

// Refusal is one refusal of a hook, for the log: no commit content, and no
// credential, which the hooks never see.
type Refusal struct {
	Rule string   `json:"rule"`
	Refs []string `json:"refs,omitempty"`
	// Reason is the first ref's; the pusher reads it too. Empty for a commit
	// message.
	Reason string `json:"reason,omitempty"`
	// Commits is how many commits a message rule refused, Commit the first.
	Commits int    `json:"commits,omitempty"`
	Commit  string `json:"commit,omitempty"`
}

// note writes a refusal to the push's state directory, best effort.
func note(r Refusal) {
	state := os.Getenv(EnvState)
	if state == "" {
		return
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return
	}
	f, err := os.OpenFile(filepath.Join(state, refusedFile), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(append(raw, '\n'))
	_ = f.Close()
}

// Refused reads what the hooks of a push refused, as far as it can be read.
// A state directory that is gone means that the update hook refused every ref.
func Refused(state string) []Refusal {
	raw, err := os.ReadFile(filepath.Join(state, refusedFile))
	if err != nil {
		if _, gone := os.Stat(state); errors.Is(gone, os.ErrNotExist) {
			return []Refusal{{Rule: RuleNoVerdict, Reason: NoVerdictRefusal}}
		}
		return nil
	}
	var out []Refusal
	for _, line := range bytes.Split(raw, []byte("\n")) {
		var r Refusal
		if json.Unmarshal(line, &r) == nil && r.Rule != "" {
			out = append(out, r)
		}
	}
	return out
}

// NoVerdictRefusal is the update hook's answer when it finds no verdict of
// pre-receive: it refuses rather than let an unchecked ref through.
const NoVerdictRefusal = "refused: this push's checks left no verdict"

// Names are the hooks this package answers.
var Names = []string{"pre-receive", "update", "post-receive"}

// Install writes the hook scripts into dir. Each execs "$QITS_GITHOST_HOOK_BIN
// hook <name>".
func Install(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// Written aside and renamed into place: during a start-first deploy the
	// other process's git may be running these very scripts.
	for _, name := range Names {
		script := "#!/bin/sh\nexec \"$" + EnvBin + "\" hook " + name + " \"$@\"\n"
		tmp, err := os.CreateTemp(dir, "."+name+"-*")
		if err != nil {
			return err
		}
		_, err = tmp.WriteString(script)
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			err = os.Chmod(tmp.Name(), 0o755)
		}
		if err == nil {
			err = os.Rename(tmp.Name(), filepath.Join(dir, name))
		}
		if err != nil {
			os.Remove(tmp.Name())
			return err
		}
	}
	return nil
}

// Main runs hook name and returns its exit code. args are the hook's own
// arguments.
func Main(name string, args []string, stdin io.Reader, stderr io.Writer) int {
	var err error
	code := 0
	switch name {
	case "pre-receive":
		code, err = preReceive(stdin, stderr)
	case "update":
		code, err = updateHook(args, stderr)
	case "post-receive":
		err = postReceive(stdin)
	default:
		err = fmt.Errorf("no hook %q", name)
	}
	if err != nil {
		fmt.Fprintf(stderr, "qits-githost: %s hook failed: %v\n", name, err)
		if name != "post-receive" { // it refuses nothing: the refs have moved
			failed := Refusal{Rule: RuleHookFailed, Reason: name + ": " + err.Error()}
			if name == "update" && len(args) > 0 {
				failed.Refs = args[:1]
			}
			note(failed)
		}
		return 1
	}
	return code
}

// readCommands reads git's "<old> <new> <ref>" lines and counts those that it
// cannot read. Only the space of ASCII divides them: git allows a no-break
// space and its kind in the name of a ref, and a line that got lost here would
// pass every rule (qits-5460).
func readCommands(r io.Reader) (out []refrules.Command, unread int, err error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		f := strings.SplitN(sc.Text(), " ", 3)
		if len(f) != 3 || f[0] == "" || f[1] == "" || f[2] == "" {
			unread++
			continue
		}
		out = append(out, refrules.Command{Old: f[0], New: f[1], Ref: f[2]})
	}
	return out, unread, sc.Err()
}

func scope() refrules.Scope {
	var s refrules.Scope
	raw := os.Getenv(EnvScope)
	if raw == "" || json.Unmarshal([]byte(raw), &s) != nil || s.Rule == "" {
		return refrules.Nothing()
	}
	return s
}

func pushOptions() []string {
	n, _ := strconv.Atoi(os.Getenv("GIT_PUSH_OPTION_COUNT"))
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, os.Getenv("GIT_PUSH_OPTION_"+strconv.Itoa(i)))
	}
	return out
}

func preReceive(stdin io.Reader, stderr io.Writer) (int, error) {
	commands, unread, err := readCommands(stdin)
	if err == nil && unread > 0 {
		err = fmt.Errorf("%d of the push's refs cannot be read", unread)
	}
	if err != nil {
		return 1, err
	}
	s := scope()
	if refused := refrules.RejectOutsideScope(commands, s); refused != nil {
		writeRefusals(stderr, refused)
		note(Refusal{Rule: RuleScope, Refs: refsOf(commands), Reason: refused[0].Reason})
		return 1, nil
	}
	if refused := refrules.RejectItemBranchDeletion(commands, s, os.Getenv(EnvRepository)); refused != nil {
		writeRefusals(stderr, refused)
		note(Refusal{Rule: RuleDeletion, Refs: refsOf(commands), Reason: refused[0].Reason})
		return 1, nil
	}
	protection := refrules.Protection{
		Ref:                os.Getenv(EnvProtectedRef),
		PushToken:          os.Getenv(EnvPushToken),
		TokenBypassAllowed: s.TokenBypassAllowed(),
	}
	if refused := protection.Check(commands, pushOptions(), fastForward); len(refused) > 0 {
		// Single refs: the update hook refuses them, the rest of the push lands.
		// The message check runs only when the seatbelt refused nothing, as in
		// the Java githost.
		reasons := map[string]string{}
		for _, r := range refused {
			reasons[r.Ref] = r.Reason
		}
		raw, _ := json.Marshal(reasons)
		return 0, os.WriteFile(filepath.Join(os.Getenv(EnvState), rejectFile), raw, 0o600)
	}
	// The verdict is always written, empty when nothing is refused: the
	// update hook refuses every ref when it finds none.
	if err := os.WriteFile(filepath.Join(os.Getenv(EnvState), rejectFile), []byte("{}"), 0o600); err != nil {
		return 1, err
	}
	return checkMessages(commands, stderr), nil
}

func refsOf(commands []refrules.Command) []string {
	refs := make([]string, 0, len(commands))
	for _, c := range commands {
		refs = append(refs, c.Ref)
	}
	return refs
}

func writeRefusals(stderr io.Writer, refused []refrules.Refusal) {
	seen := map[string]bool{}
	for _, r := range refused {
		line := r.Ref + ": " + r.Reason
		if !seen[line] {
			seen[line] = true
			fmt.Fprintln(stderr, line)
		}
	}
}

// fastForward reports whether c moves its ref forward. JGit's ReceivePack
// tells the pre-receive hook; git-core does not, so ask git.
func fastForward(c refrules.Command) bool {
	return exec.Command("git", "merge-base", "--is-ancestor", c.Old, c.New).Run() == nil
}

// checkMessages refuses the whole push when a commit new to the repository
// has a message in no accepted form. A repository with no ref at all adopts
// its history unchecked; a fault reading the repository lets the push
// through (the host is broken, not the push).
func checkMessages(commands []refrules.Command, stderr io.Writer) int {
	hasRef, err := gitOut(nil, "for-each-ref", "--count=1", "--format=%(objectname)")
	if err != nil {
		fmt.Fprintf(os.Stderr, "qits-githost: could not read the refs; commit messages not checked: %v\n", err)
		return 0
	}
	if len(bytes.TrimSpace(hasRef)) == 0 {
		return 0
	}
	var tips bytes.Buffer
	for _, c := range commands {
		if c.Kind() != "DELETE" {
			fmt.Fprintf(&tips, "%s^{}\n", c.New)
		}
	}
	if tips.Len() == 0 {
		return 0
	}
	peeled, err := gitOut(&tips, "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		fmt.Fprintf(os.Stderr, "qits-githost: could not read the pushed tips; commit messages not checked: %v\n", err)
		return 0
	}
	args := []string{"rev-list", "--no-commit-header", "--format=%H%x00%P%x00%B%x01", "--max-count=" + strconv.Itoa(refrules.WalkCap+1)}
	starts := 0
	for _, line := range strings.Split(string(peeled), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[1] == "commit" {
			args = append(args, f[0])
			starts++
		}
	}
	if starts == 0 {
		return 0
	}
	out, err := gitOut(nil, append(args, "--not", "--all")...)
	if err != nil {
		fmt.Fprintf(os.Stderr, "qits-githost: could not walk the pushed commits; commit messages not checked: %v\n", err)
		return 0
	}
	var offenders []refrules.Offender
	seen := 0
	for _, rec := range bytes.Split(out, []byte("\x01\n")) {
		f := bytes.SplitN(rec, []byte{0}, 3)
		if len(f) != 3 {
			continue
		}
		seen++
		if seen > refrules.WalkCap {
			return refuseMessages(commands, stderr, offenders, true)
		}
		parents := len(strings.Fields(string(f[1])))
		message := string(f[2])
		if !refrules.Complies(message, parents) {
			offenders = append(offenders, refrules.Offender{SHA: string(f[0]), Subject: refrules.FirstLine(message)})
		}
	}
	if len(offenders) == 0 {
		return 0
	}
	return refuseMessages(commands, stderr, offenders, false)
}

func refuseMessages(commands []refrules.Command, stderr io.Writer, offenders []refrules.Offender, capExceeded bool) int {
	for _, line := range refrules.Explanation(offenders, capExceeded) {
		fmt.Fprintln(stderr, line)
	}
	reason := refrules.MessageRejection
	if capExceeded {
		reason = refrules.CapRejection
	}
	for _, c := range commands {
		fmt.Fprintln(stderr, c.Ref+": "+reason)
	}
	refusal := Refusal{Rule: RuleCommitMessage, Refs: refsOf(commands), Commits: len(offenders)}
	if capExceeded {
		refusal.Reason = reason
	}
	if len(offenders) > 0 {
		refusal.Commit = offenders[0].SHA
	}
	note(refusal)
	return 1
}

// gitOut runs git in the hook's environment, which carries the quarantine
// that makes the pushed objects readable.
func gitOut(stdin io.Reader, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Stdin = stdin
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func updateHook(args []string, stderr io.Writer) (int, error) {
	if len(args) < 1 {
		return 1, errors.New("update hook without a ref")
	}
	// Fail closed: no state or no verdict refuses the ref, never allows it.
	state := os.Getenv(EnvState)
	if state == "" {
		fmt.Fprintln(stderr, args[0]+": "+NoVerdictRefusal)
		return 1, nil
	}
	raw, err := os.ReadFile(filepath.Join(state, rejectFile))
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(stderr, args[0]+": "+NoVerdictRefusal)
		note(Refusal{Rule: RuleNoVerdict, Refs: args[:1], Reason: NoVerdictRefusal})
		return 1, nil
	}
	if err != nil {
		return 1, err
	}
	reasons := map[string]string{}
	if err := json.Unmarshal(raw, &reasons); err != nil {
		return 1, err
	}
	if reason, ok := reasons[args[0]]; ok {
		fmt.Fprintln(stderr, args[0]+": "+reason)
		note(Refusal{Rule: RuleProtectedRef, Refs: args[:1], Reason: reason})
		return 1, nil
	}
	return 0, nil
}

func postReceive(stdin io.Reader) error {
	state := os.Getenv(EnvState)
	if state == "" {
		return nil
	}
	f, err := os.OpenFile(filepath.Join(state, ReceivedFile), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, stdin); err != nil {
		f.Close()
		return err
	}
	// On disk before git answers: a restart replays it (server.Recover).
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Received reads the refs a push moved from its state directory. A line that a
// crash cut off is left out.
func Received(state string) ([]refrules.Command, error) {
	f, err := os.Open(filepath.Join(state, ReceivedFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	moves, _, err := readCommands(f)
	return moves, err
}
