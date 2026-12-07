// Package forge runs git against a repository's backup twin on an outside
// forge (qits-3386, epic qits-3368): the backup push, the reads of the twin
// and the twin check, with the forge credential the sign-in terminal stored.
//
// The credential lives in one file, a git credential store
// (<data dir>/credentials/git-credentials, 0600 in a 0700 directory). git
// reads it through its own store helper, so the credential never reaches an
// argument, an environment variable, a remote url, a ref or a config file of
// any repository. The helper is configured through GIT_CONFIG_COUNT, so not
// even the file's path is on the process list. Every ambient helper is
// cleared first: only this store answers. Redirects are not followed, so a
// forge cannot send the credential to another host, and only the protocols
// in Protocols (https) are allowed.
package forge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
)

// Git runs git verbs against a forge.
type Git struct {
	// Bin is the git binary.
	Bin string
	// Credentials is the path of the credential store file.
	Credentials string
	// Protocols are the transports git may use (GIT_ALLOW_PROTOCOL);
	// empty is "https".
	Protocols string
	// Timeout bounds one call; zero is two minutes.
	Timeout time.Duration
}

// ErrTarget is a url git is not handed: not a plain url on an allowed
// protocol, or one carrying credentials.
var ErrTarget = errors.New("forge: not a url this host pushes to")

// Failure is a git call that did not succeed. Output is git's own words,
// which never hold the credential: the url has none and the helper never
// prints it.
type Failure struct {
	Verb   string
	Code   int
	Output string
}

func (f *Failure) Error() string {
	return fmt.Sprintf("git %s failed [%d]\n%s", f.Verb, f.Code, strings.TrimSpace(f.Output))
}

func (g *Git) protocols() string {
	if g.Protocols == "" {
		return "https"
	}
	return g.Protocols
}

func (g *Git) timeout() time.Duration {
	if g.Timeout <= 0 {
		return 2 * time.Minute
	}
	return g.Timeout
}

// Prepare makes the credential store: its directory 0700 and the file 0600,
// empty when new. It is safe to call again.
func (g *Git) Prepare() error {
	if err := os.MkdirAll(filepath.Dir(g.Credentials), 0o700); err != nil {
		return err
	}
	if err := os.Chmod(filepath.Dir(g.Credentials), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(g.Credentials, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Chmod(g.Credentials, 0o600)
}

// Check refuses a url git must not be handed: it must be a plain url on an
// allowed protocol with a host, and no user, password, query or fragment.
func (g *Git) Check(raw string) error {
	if raw == "" || strings.TrimSpace(raw) != raw || strings.HasPrefix(raw, "-") ||
		strings.ContainsFunc(raw, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return ErrTarget
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Host == "" || u.Opaque != "" || u.RawQuery != "" || u.Fragment != "" {
		return ErrTarget
	}
	for _, p := range strings.Split(g.protocols(), ":") {
		if strings.EqualFold(u.Scheme, p) {
			return nil
		}
	}
	return ErrTarget
}

// Env is the environment of a git call to a forge. interactive leaves
// prompting on, for the sign-in terminal.
func (g *Git) Env(interactive bool) []string {
	var env []string
	for _, kv := range gitrepo.BaseEnv() {
		if strings.HasPrefix(kv, "GIT_TERMINAL_PROMPT=") && interactive || strings.HasPrefix(kv, "SSH_ASKPASS=") ||
			strings.HasPrefix(kv, "LC_ALL=") || strings.HasPrefix(kv, "LANG=") {
			continue
		}
		env = append(env, kv)
	}
	config := [][2]string{
		{"credential.helper", ""},
		{"credential.helper", "store --file=" + g.Credentials},
		{"http.followRedirects", "false"},
		{"core.askPass", ""},
	}
	env = append(env, "LC_ALL=C", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_ALLOW_PROTOCOL="+g.protocols(),
		"GIT_CONFIG_COUNT="+strconv.Itoa(len(config)))
	for i, kv := range config {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}
	return env
}

// Command is the git process for args in the repository gitDir, prompting
// when interactive. It is not started.
func (g *Git) Command(ctx context.Context, gitDir string, interactive bool, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, g.Bin, args...)
	cmd.Dir = gitDir
	cmd.Env = append(g.Env(interactive), "GIT_DIR="+gitDir)
	return cmd
}

// Run runs git with args in the repository gitDir, without prompting, and
// returns its output (stdout and stderr together, as git interleaves them).
// gitDir "" runs it outside any repository, in an empty scratch directory.
// A non-zero exit is a *Failure.
func (g *Git) Run(ctx context.Context, gitDir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, g.timeout())
	defer cancel()
	var cmd *exec.Cmd
	if gitDir == "" {
		scratch, err := os.MkdirTemp("", "qits-forge-")
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(scratch)
		cmd = exec.CommandContext(ctx, g.Bin, args...)
		cmd.Dir = scratch
		cmd.Env = append(g.Env(false), "GIT_CEILING_DIRECTORIES="+filepath.Dir(scratch))
	} else {
		cmd = g.Command(ctx, gitDir, false, args...)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if err == nil {
		return out.String(), nil
	}
	code := -1
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	}
	text := out.String()
	if ctx.Err() != nil {
		text = strings.TrimSpace(text + "\nfatal: the forge did not answer within " + g.timeout().String())
	}
	return out.String(), &Failure{Verb: args[0], Code: code, Output: text}
}

// LsRemote lists the twin's refs matching refs (every ref when none), from
// the repository gitDir ("" for none).
func (g *Git) LsRemote(ctx context.Context, gitDir, twin string, refs ...string) (map[string]string, error) {
	if err := g.Check(twin); err != nil {
		return nil, err
	}
	out, err := g.Run(ctx, gitDir, append([]string{"ls-remote", "--end-of-options", twin}, refs...)...)
	if err != nil {
		return nil, err
	}
	return ParseRefs(out), nil
}

// ParseRefs reads "<sha>\t<ref>" lines into ref -> sha.
func ParseRefs(out string) map[string]string {
	refs := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		sha, ref, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if ok && sha != "" && ref != "" {
			refs[ref] = sha
		}
	}
	return refs
}

// Outcomes of a backup (qits-projects' BackupOutcome).
const (
	Succeeded    = "SUCCEEDED"
	AuthRequired = "AUTH_REQUIRED"
	Unreachable  = "UNREACHABLE"
	Failed       = "FAILED"
)

// authSignatures are the auth failures of an https forge, matched anywhere
// in git's output (qits-projects' GitRemoteAuth.isAuthFailure).
var authSignatures = []string{
	"could not read Username",
	"Authentication failed for",
	"HTTP Basic: Access denied",
	"The requested URL returned error: 403",
}

// IsAuthFailure reports whether git's output says the forge wants
// credentials it was not given.
func IsAuthFailure(output string) bool {
	for _, s := range authSignatures {
		if strings.Contains(output, s) {
			return true
		}
	}
	// GitHub answers a private repository it will not show with "not found".
	if i := strings.Index(output, "repository '"); i >= 0 {
		rest := output[i+len("repository '"):]
		if j := strings.IndexByte(rest, '\''); j >= 0 && strings.HasPrefix(rest[j:], "' not found") {
			return true
		}
	}
	return false
}

// unreachable are git's words for a forge it could not reach.
var unreachable = []string{"could not resolve host", "couldn't resolve host", "connection refused", "connection timed out",
	"operation timed out", "network is unreachable", "no route to host", "failed to connect", "did not answer within"}

// Classify says what kind of failure git's output is
// (BackupPushService.classify).
func Classify(output string) string {
	if IsAuthFailure(output) {
		return AuthRequired
	}
	lower := strings.ToLower(output)
	for _, s := range unreachable {
		if strings.Contains(lower, s) {
			return Unreachable
		}
	}
	return Failed
}

// MaxDetail is the longest detail the row's last_backup_detail takes.
const MaxDetail = 1000

// ShortDetail is the failure's first line plus git's decisive line, capped
// to MaxDetail (qits-projects' RepositoryService.shortDetail): the first
// "fatal:" line, else the last "error:" line, else the last non-blank line.
func ShortDetail(detail string) string {
	lines := strings.Split(strings.TrimSpace(detail), "\n")
	first := strings.TrimSpace(lines[0])
	if first == "" {
		return ""
	}
	gitLine := decisive(lines[1:])
	if gitLine == first {
		gitLine = ""
	}
	if gitLine == "" {
		return cut(first, MaxDetail)
	}
	f, g := []rune(first), []rune(gitLine)
	if len(f)+1+len(g) <= MaxDetail {
		return first + "\n" + gitLine
	}
	if len(g) >= MaxDetail {
		return cut(gitLine, MaxDetail)
	}
	return ellipsize(f, MaxDetail-len(g)-1) + "\n" + gitLine
}

func decisive(rest []string) string {
	var lastError, lastLine string
	for _, l := range rest {
		s := strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(s, "fatal:"):
			return s
		case strings.HasPrefix(s, "error:"):
			lastError = s
		}
		if s != "" {
			lastLine = s
		}
	}
	if lastError != "" {
		return lastError
	}
	return lastLine
}

// cut keeps the first max characters of s.
func cut(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// ellipsize cuts r, longer than max, to max characters, the last one "…".
func ellipsize(r []rune, max int) string {
	if max <= 0 {
		return ""
	}
	return string(r[:max-1]) + "…"
}

// FirstErrorLine is git's first "fatal:" or "error:" line, else its first
// line, else the exit code (BackupTwinCheck.firstErrorLine).
func FirstErrorLine(f *Failure) string {
	var first string
	for _, l := range strings.Split(f.Output, "\n") {
		s := strings.TrimSpace(l)
		if strings.HasPrefix(s, "fatal:") || strings.HasPrefix(s, "error:") {
			return s
		}
		if first == "" && s != "" {
			first = s
		}
	}
	if first != "" {
		return first
	}
	return "exit " + strconv.Itoa(f.Code)
}
