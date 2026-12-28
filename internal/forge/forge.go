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
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
)

// EgressConfig routes forge git calls through qits-egress-goservice when a
// project wrapper declares a matching egress route.
type EgressConfig struct {
	BaseURL string                                // e.g. http://dev-qits-egress-goservice:8081
	Token   func(context.Context) (string, error) // service OIDC bearer
	Resolve func(ctx context.Context, projectID, targetURL string) (string, bool)
}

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
	// Egress optionally routes project-scoped git calls through qits-egress-goservice.
	Egress *EgressConfig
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
	return g.runWithEnv(ctx, gitDir, g.Env(false), "", args...)
}

// RunRemote validates rawURL with Check and runs git in gitDir with beforeURL,
// the target remote URL, and afterURL. When Egress is configured, projectID is
// non-empty, and a project egress route matches rawURL, git connects to the
// egress gateway URL with the service OIDC bearer instead of git-credentials,
// and the bearer is scrubbed from any captured output or error.
func (g *Git) RunRemote(ctx context.Context, projectID, gitDir, rawURL string, beforeURL []string, afterURL ...string) (string, error) {
	if err := g.Check(rawURL); err != nil {
		return "", err
	}
	if g.Egress != nil && g.Egress.Resolve != nil && strings.TrimSpace(projectID) != "" {
		if gatewayURL, ok := g.Egress.Resolve(ctx, projectID, rawURL); ok {
			return g.runViaEgress(ctx, gitDir, rawURL, gatewayURL, beforeURL, afterURL...)
		}
	}
	args := make([]string, 0, len(beforeURL)+1+len(afterURL))
	args = append(args, beforeURL...)
	args = append(args, rawURL)
	args = append(args, afterURL...)
	return g.Run(ctx, gitDir, args...)
}

func (g *Git) runViaEgress(ctx context.Context, gitDir, rawURL, gatewayURL string, beforeURL []string, afterURL ...string) (string, error) {
	u, err := url.Parse(gatewayURL)
	if err != nil || u.Host == "" || u.User != nil || u.Opaque != "" ||
		(!strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https")) {
		return "", errors.New("forge: invalid egress gateway url")
	}
	if g.Egress == nil || g.Egress.Token == nil {
		return "", errors.New("forge: egress token source is not configured")
	}
	bearer, err := g.Egress.Token(ctx)
	if err != nil {
		return "", fmt.Errorf("forge: could not acquire egress bearer token: %w", err)
	}
	if strings.TrimSpace(bearer) == "" {
		return "", errors.New("forge: egress token source returned an empty bearer token")
	}
	if strings.ContainsAny(bearer, "\r\n\x00") {
		return "", errors.New("forge: egress bearer token contains invalid characters")
	}
	scheme := strings.ToLower(u.Scheme)
	origin := scheme + "://" + u.Host
	args := make([]string, 0, len(beforeURL)+1+len(afterURL))
	args = append(args, beforeURL...)
	args = append(args, gatewayURL)
	args = append(args, afterURL...)
	out, err := g.runWithEnv(ctx, gitDir, g.egressEnv(origin, scheme, bearer), bearer, args...)
	// A reader knows the repository by its own url, not by the gateway's.
	var f *Failure
	if errors.As(err, &f) {
		f.Output = strings.ReplaceAll(f.Output, gatewayURL, rawURL)
	}
	return strings.ReplaceAll(out, gatewayURL, rawURL), err
}

func (g *Git) egressEnv(origin, protocol, bearer string) []string {
	var env []string
	for _, kv := range gitrepo.BaseEnv() {
		if strings.HasPrefix(kv, "SSH_ASKPASS=") ||
			strings.HasPrefix(kv, "LC_ALL=") || strings.HasPrefix(kv, "LANG=") {
			continue
		}
		env = append(env, kv)
	}
	config := [][2]string{
		{"credential.helper", ""},
		{"http.followRedirects", "false"},
		{"http." + origin + ".extraHeader", "Authorization: Bearer " + bearer},
	}
	env = append(env, "LC_ALL=C", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_ALLOW_PROTOCOL="+protocol,
		"GIT_CONFIG_COUNT="+strconv.Itoa(len(config)))
	for i, kv := range config {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}
	return env
}

func (g *Git) runWithEnv(ctx context.Context, gitDir string, env []string, secret string, args ...string) (string, error) {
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
		cmd.Env = append(env, "GIT_CEILING_DIRECTORIES="+filepath.Dir(scratch))
	} else {
		cmd = exec.CommandContext(ctx, g.Bin, args...)
		cmd.Dir = gitDir
		cmd.Env = append(env, "GIT_DIR="+gitDir)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	captured := scrubSecret(out.String(), secret)
	if err == nil {
		return captured, nil
	}
	code := -1
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	}
	text := captured
	if ctx.Err() != nil {
		text = strings.TrimSpace(text + "\nfatal: the forge did not answer within " + g.timeout().String())
	}
	return captured, &Failure{Verb: args[0], Code: code, Output: text}
}

func scrubSecret(s, secret string) string {
	if secret == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "[redacted]")
}

// LsRemote lists the twin's refs matching refs (every ref when none), from
// the repository gitDir ("" for none).
func (g *Git) LsRemote(ctx context.Context, gitDir, twin string, refs ...string) (map[string]string, error) {
	return g.LsRemoteForProject(ctx, "", gitDir, twin, refs...)
}

// LsRemoteForProject lists the twin's refs matching refs (every ref when none),
// routing through projectID's egress gateway route when declared.
func (g *Git) LsRemoteForProject(ctx context.Context, projectID, gitDir, twin string, refs ...string) (map[string]string, error) {
	out, err := g.RunRemote(ctx, projectID, gitDir, twin, []string{"ls-remote", "--end-of-options"}, refs...)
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

// authSignatures are the auth failures of an https forge, matched anywhere
// in git's output (qits-projects' GitRemoteAuth.isAuthFailure).
var authSignatures = []string{
	"could not read Username",
	"Authentication failed for",
	"HTTP Basic: Access denied",
	"The requested URL returned error: 401",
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
		return apigen.RepositoryRowLastBackupOutcomeAuthRequired.String()
	}
	lower := strings.ToLower(output)
	for _, s := range unreachable {
		if strings.Contains(lower, s) {
			return apigen.RepositoryRowLastBackupOutcomeUnreachable.String()
		}
	}
	return apigen.RepositoryRowLastBackupOutcomeFailed.String()
}

// MaxDetail is the longest detail the row's last_backup_detail takes.
const MaxDetail = 1000

// ShortDetail is the failure's first line plus git's decisive line, capped
// to MaxDetail (qits-projects' RepositoryService.shortDetail): the first
// "fatal:" line, else the last "error:" line, else the last non-blank line.
// Where there is room, what the forge said follows: git's own line does not
// say why a forge refused a push.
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
	short := withGitLine(first, gitLine)
	room := MaxDetail - len([]rune(short)) - 1
	said := Said(detail, room)
	if said == "" || said == gitLine {
		return short
	}
	return short + "\n" + said
}

func withGitLine(first, gitLine string) string {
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

var (
	// tokens are the forms of the forges' access tokens, and a url's userinfo.
	tokens = regexp.MustCompile(`(?:gh[a-z]_|github_pat_|glpat-)[A-Za-z0-9_.-]+|://[^/\s@]+@`)
	// noise is what a forge repeats at every refusal and says nothing of this one.
	noise = regexp.MustCompile(`(?i)docs\.github\.com|learn how|^locations:$|^resolve the following`)
)

// Said is what the forge said about a push, at most max characters: the
// "remote:" lines and the refs it rejected, without ornaments, blank lines and
// tokens.
func Said(output string, max int) string {
	if max <= 0 {
		return ""
	}
	var lines []string
	for _, l := range strings.FieldsFunc(output, func(r rune) bool { return r == '\n' || r == '\r' }) {
		s, remote := strings.CutPrefix(strings.TrimSpace(l), "remote:")
		if !remote && !strings.HasPrefix(s, "! [") {
			continue
		}
		s = strings.Map(func(r rune) rune {
			if r == '—' || !unicode.IsPrint(r) {
				return -1
			}
			return r
		}, s)
		s = tokens.ReplaceAllString(strings.TrimSpace(s), "[redacted]")
		if !strings.ContainsFunc(s, unicode.IsLetter) || noise.MatchString(s) {
			continue
		}
		lines = append(lines, s)
	}
	said := strings.Join(lines, "\n")
	if r := []rune(said); len(r) > max {
		return ellipsize(r, max)
	}
	return said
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
