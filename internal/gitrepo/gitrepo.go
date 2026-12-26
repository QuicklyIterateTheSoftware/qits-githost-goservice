// Package gitrepo keeps the bare repositories on disk and runs git against
// them. A repository is the directory <root>/<id>.git and nothing else: its
// existence, its refs and its objects are all on disk, and git is the only
// thing that reads or writes them.
package gitrepo

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// idPattern is the storage id: the Java githost's REPO_ID_PATTERN.
var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,63}$`)

// IDPattern is idPattern as text, for error messages.
const IDPattern = "[A-Za-z0-9][A-Za-z0-9-]{0,63}"

// ValidID reports whether id is a storage id this host serves.
func ValidID(id string) bool { return idPattern.MatchString(id) }

// ZeroSHA is git's all-zero object id: "no object" in a ref update.
const ZeroSHA = "0000000000000000000000000000000000000000"

// Store is the directory of bare repositories.
type Store struct {
	// Root holds one <id>.git directory per repository.
	Root string
	// Git is the git binary; "git" when empty.
	Git string
}

// NewStore makes root if needed and returns the store.
func NewStore(root, git string) (*Store, error) {
	if err := os.MkdirAll(root, 0o750); err != nil {
		return nil, err
	}
	if git == "" {
		git = "git"
	}
	return &Store{Root: root, Git: git}, nil
}

// Path is the directory of repository id.
func (s *Store) Path(id string) string { return filepath.Join(s.Root, id+".git") }

// ErrUnreadable is a repository whose directory cannot be read, so nobody
// can tell what it holds, or whether it is there. It is never "no such
// repository" (qits-4667). Its text names no path and no cause, so an answer
// may carry it; the error Open returns has both, for the log.
var ErrUnreadable = errors.New("the repository's directory cannot be read")

type unreadableError struct {
	id    string
	cause error
}

func (e *unreadableError) Error() string {
	return "repository " + e.id + " cannot be read: " + e.cause.Error()
}

func (e *unreadableError) Is(target error) bool { return target == ErrUnreadable }

func (e *unreadableError) Unwrap() error { return e.cause }

// Open returns the repository, or nil and no error when there is none at id.
// There is none only when the store itself is there and <id>.git is not in
// it. Everything else is ErrUnreadable: a missing store (its volume is not
// mounted), a permission or I/O error, and a directory that is no git
// repository.
func (s *Store) Open(id string) (*Repo, error) {
	if !ValidID(id) {
		return nil, nil
	}
	dir := s.Path(id)
	var err error
	// Twice, because a repository can be placed or removed (one rename)
	// between two of these reads.
	for range 2 {
		if err = probe(dir); err == nil {
			return &Repo{ID: id, Dir: dir, git: s.Git}, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			break
		}
		if _, derr := os.Lstat(dir); derr == nil {
			continue // it is there, and a part of it is missing
		} else if !errors.Is(derr, fs.ErrNotExist) {
			err = derr
			break
		}
		if _, err = os.Stat(s.Root); err == nil {
			return nil, nil
		}
		break
	}
	return nil, &unreadableError{id, err}
}

// headForm is what git takes as a HEAD: a ref below refs/, or an object id.
var headForm = regexp.MustCompile(`^(ref:\s*refs/|[0-9a-f]{40})`)

// probe checks what git itself checks before it takes dir for a repository:
// HEAD, objects/ and refs/. Without them git http-backend answers 404.
func probe(dir string) error {
	head, err := os.ReadFile(filepath.Join(dir, "HEAD"))
	if err != nil {
		return err
	}
	if !headForm.Match(head) {
		return errors.New("its HEAD names no ref and no commit")
	}
	for _, sub := range []string{"objects", "refs"} {
		// The trailing "/." needs a directory this process may enter.
		if _, err := os.Stat(filepath.Join(dir, sub) + "/."); err != nil {
			return err
		}
	}
	return nil
}

// Exists reports whether repository id is on disk. Its error is Open's.
func (s *Store) Exists(id string) (bool, error) {
	repo, err := s.Open(id)
	return repo != nil, err
}

// ErrExists is returned by Create when the repository is already there.
var ErrExists = errors.New("gitrepo: repository exists")

// Create makes an empty bare repository whose HEAD names defaultBranch. It
// builds the repository in a scratch directory and renames it into place, so
// a reader never sees half a repository and two creates of one id make one.
func (s *Store) Create(ctx context.Context, id, defaultBranch string) (*Repo, error) {
	if !ValidID(id) {
		return nil, fmt.Errorf("gitrepo: %q is not a repository id", id)
	}
	if there, err := s.Exists(id); err != nil {
		return nil, err
	} else if there {
		return nil, ErrExists
	}
	tmp := filepath.Join(s.Root, ".create-"+id+"-"+random())
	defer os.RemoveAll(tmp)
	if out, err := s.command(ctx, "", nil, "init", "--quiet", "--bare", "--initial-branch="+defaultBranch, tmp).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("gitrepo: git init %s: %w: %s", id, ended(ctx, err), bytes.TrimSpace(out))
	}
	if err := os.Rename(tmp, s.Path(id)); err != nil {
		if there, _ := s.Exists(id); there {
			return nil, ErrExists
		}
		return nil, fmt.Errorf("gitrepo: placing %s: %w", id, err)
	}
	return s.Open(id)
}

// Delete removes repository id. It reports false when there was none.
func (s *Store) Delete(id string) (bool, error) {
	if there, err := s.Exists(id); err != nil || !there {
		return false, err
	}
	trash := filepath.Join(s.Root, ".delete-"+id+"-"+random())
	if err := os.Rename(s.Path(id), trash); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return true, os.RemoveAll(trash)
}

// List returns the id of every <id>.git in the store, sorted, and why the
// unreadable ones among them cannot be read (Open's error, by id). An
// unreadable repository stays in ids: left out, it would look deleted
// (qits-4760). One deleted while List runs is in neither.
func (s *Store) List() (ids []string, unreadable map[string]error, err error) {
	entries, err := os.ReadDir(s.Root)
	if err != nil {
		return nil, nil, err
	}
	unreadable = map[string]error{}
	for _, e := range entries {
		// Whatever has the name counts, as for Open: a failing disk may not
		// even tell that it is a directory.
		id, ok := strings.CutSuffix(e.Name(), ".git")
		if !ok || !ValidID(id) {
			continue
		}
		repo, err := s.Open(id)
		if err != nil {
			unreadable[id] = err
		} else if repo == nil {
			continue
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, unreadable, nil
}

func (s *Store) command(ctx context.Context, dir string, env []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, s.Git, args...)
	cmd.Dir = dir
	cmd.Env = append(BaseEnv(), env...)
	return cmd
}

// Version is git's version as major and minor, from `git version`.
func Version(git string) (major, minor int, err error) {
	out, err := exec.Command(git, "version").Output()
	if err != nil {
		return 0, 0, err
	}
	fields := strings.Fields(string(out))
	if len(fields) < 3 {
		return 0, 0, fmt.Errorf("git version said %q", out)
	}
	parts := strings.SplitN(fields[2], ".", 3)
	if len(parts) < 2 {
		return 0, 0, fmt.Errorf("git version said %q", out)
	}
	if major, err = strconv.Atoi(parts[0]); err == nil {
		minor, err = strconv.Atoi(parts[1])
	}
	return major, minor, err
}

// PackReuse is the pack.allowPackReuse value git supports best: "multi"
// from 2.44 on, else "true".
func PackReuse(major, minor int) string {
	if major > 2 || major == 2 && minor >= 44 {
		return "multi"
	}
	return "true"
}

// BaseEnv is the environment every git process gets: this process's
// environment without any GIT_ variable that could point git elsewhere, plus
// no system config and no prompts.
func BaseEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_LITERAL_PATHSPECS=1")
}

func random() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Repo is one bare repository.
type Repo struct {
	ID  string
	Dir string
	git string
}

// Error is a failed git command, with what it wrote to stderr.
type Error struct {
	// Repo is the id of the repository git ran in.
	Repo   string
	Args   []string
	Code   int
	Stderr string
	// Err is the context error when the request context ended git (cancelled
	// or past its deadline), else nil.
	Err error
}

// Unwrap is the context error, so errors.Is(err, context.Canceled) tells a
// caller that went away from a git that failed.
func (e *Error) Unwrap() error { return e.Err }

func (e *Error) Error() string {
	msg := fmt.Sprintf("git %s: exit %d: %s", strings.Join(e.Args, " "), e.Code, strings.TrimSpace(e.Stderr))
	if e.Repo != "" {
		msg = "repository " + e.Repo + ": " + msg
	}
	if e.Err != nil {
		msg += " (" + e.Err.Error() + ")"
	}
	return msg
}

// Run runs git in the repository with stdin (may be nil) and returns stdout.
// A non-zero exit is an *Error.
func (r *Repo) Run(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	return r.RunEnv(ctx, nil, stdin, args...)
}

// RunEnv is Run with extra environment.
func (r *Repo) RunEnv(ctx context.Context, env []string, stdin io.Reader, args ...string) ([]byte, error) {
	out, _, err := r.run(ctx, env, stdin, args...)
	return out, err
}

// run is RunEnv that also returns what git said on stderr.
func (r *Repo) run(ctx context.Context, env []string, stdin io.Reader, args ...string) (out []byte, said string, err error) {
	cmd := exec.CommandContext(ctx, r.git, append([]string{"--git-dir=" + r.Dir}, args...)...)
	cmd.Dir = r.Dir
	cmd.Env = append(BaseEnv(), env...)
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			err = &Error{Repo: r.ID, Args: args, Code: exit.ExitCode(), Stderr: stderr.String(), Err: ctx.Err()}
		} else {
			err = ended(ctx, err)
		}
	}
	return stdout.Bytes(), stderr.String(), err
}

// UpdateRef runs git update-ref with args. A caller who leaves before it does
// not move the ref; one who leaves while it runs does not end it: a git killed
// half way may have moved the ref with nobody to announce it, or leave its
// lock behind.
func (r *Repo) UpdateRef(ctx context.Context, args ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := r.Run(context.WithoutCancel(ctx), nil, append([]string{"update-ref"}, args...)...)
	return err
}

// MoveBranchTo deletes ref branch and has ref kept hold its commit sha, in one
// ref transaction: both happen or neither. there says that kept holds sha
// already. The branch must be at sha, and kept must be as there says, or
// nothing changes. git writes kept before it deletes the branch, so a crash
// between the two leaves both. A caller who leaves is treated as by UpdateRef.
func (r *Repo) MoveBranchTo(ctx context.Context, branch, kept, sha string, there bool, reflog string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	keep := "create " + kept + "\x00" + sha + "\x00"
	if there {
		keep = "verify " + kept + "\x00" + sha + "\x00"
	}
	_, err := r.Run(context.WithoutCancel(ctx), strings.NewReader(keep+"delete "+branch+"\x00"+sha+"\x00"),
		"update-ref", "-m", reflog, "--stdin", "-z")
	return err
}

// ended is err with the context error in it when ctx has ended: a git that was
// killed for it says only "signal: killed".
func ended(ctx context.Context, err error) error {
	if cerr := ctx.Err(); cerr != nil && !errors.Is(err, cerr) {
		return fmt.Errorf("%w: %w", cerr, err)
	}
	return err
}

// ExitCode is the exit code of a failed git command, or -1.
func ExitCode(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return -1
}

// DefaultBranch is the branch HEAD names, without refs/heads/.
func (r *Repo) DefaultBranch(ctx context.Context) (string, error) {
	ref, err := r.HeadRef(ctx)
	if err != nil {
		return "", err
	}
	return strings.TrimPrefix(ref, "refs/heads/"), nil
}

// HeadRef is the full ref HEAD names, e.g. refs/heads/main.
func (r *Repo) HeadRef(ctx context.Context) (string, error) {
	out, err := r.Run(ctx, nil, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// SetHead points HEAD at ref, a full ref such as refs/heads/main. As with
// UpdateRef, a caller who leaves before it does not move HEAD, and one who
// leaves while it runs does not end it.
func (r *Repo) SetHead(ctx context.Context, ref string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := r.Run(context.WithoutCancel(ctx), nil, "symbolic-ref", "HEAD", ref)
	return err
}

// IsAncestor reports whether commit ancestor is reachable from commit
// descendant; a commit is its own ancestor. git's exit 1 is false; any other
// failure is an error.
func (r *Repo) IsAncestor(ctx context.Context, ancestor, descendant string) (bool, error) {
	_, err := r.Run(ctx, nil, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	if ExitCode(err) == 1 {
		return false, nil
	}
	return false, err
}

// ResolveCommit resolves rev (a ref, tag or sha) to the commit it names,
// peeling annotated tags. ok is false when rev names no commit here.
func (r *Repo) ResolveCommit(ctx context.Context, rev string) (sha string, ok bool, err error) {
	return r.resolve(ctx, rev, "^{commit}")
}

// Resolve resolves rev to the object it names, without peeling.
func (r *Repo) Resolve(ctx context.Context, rev string) (sha string, ok bool, err error) {
	return r.resolve(ctx, rev, "")
}

func (r *Repo) resolve(ctx context.Context, rev, suffix string) (string, bool, error) {
	if rev == "" || strings.HasPrefix(rev, "-") {
		return "", false, nil
	}
	out, err := r.Run(ctx, nil, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+suffix)
	if err != nil {
		return "", false, r.Fault(err)
	}
	return strings.TrimSpace(string(out)), true, nil
}

// notThere are the lines git writes on stderr for a rev that names nothing
// although nothing is wrong: a peel to another type (a tree asked for as a
// commit) and a symbolic ref whose target does not exist. git 2.39 to 2.53
// word them the same.
var notThere = regexp.MustCompile(`^(error: .+: expected [a-z]+ type, but the object dereferences to [a-z]+ type|warning: ignoring dangling symref \S+)$`)

// Fault sorts the error of a git call that asks whether something is there
// (rev-parse --verify --quiet, cat-file -e). It returns nil when git said
// "not there": exit 1, and nothing on stderr but notThere lines. Anything
// else (exit 128, or exit 1 with a read error or a broken ref on stderr) is
// a fault, returned as it is. git takes a ref or pack file it cannot open for
// one that is not there and says nothing, so "not there" also needs a
// readable repository (Readable).
func (r *Repo) Fault(err error) error {
	var e *Error
	if !errors.As(err, &e) || e.Code != 1 {
		return err
	}
	for _, line := range strings.Split(strings.TrimSpace(e.Stderr), "\n") {
		if line != "" && !notThere.MatchString(line) {
			return err
		}
	}
	return r.Readable()
}

// Lacks reports that the repository surely does not hold object sha, a full
// object id. A check that failed is no "surely": git takes a loose object it
// may not reach for one that is not there, so its file is looked for too.
func (r *Repo) Lacks(ctx context.Context, sha string) bool {
	_, err := r.Run(ctx, nil, "cat-file", "-e", sha)
	if err == nil || r.Fault(err) != nil {
		return false
	}
	_, err = os.Lstat(filepath.Join(r.Dir, "objects", sha[:2], sha[2:]))
	return errors.Is(err, fs.ErrNotExist)
}

// Readable checks what git skips without a word: every file under refs/ and
// every file in objects/pack must open. It is the check behind each "not
// there" answer.
func (r *Repo) Readable() error {
	check := func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			err = canOpen(path)
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil // gone since it was listed (a repack, a deleted ref): not unreadable
		}
		return err
	}
	err := filepath.WalkDir(filepath.Join(r.Dir, "refs"), check)
	if err == nil {
		err = filepath.WalkDir(filepath.Join(r.Dir, "objects", "pack"), check)
	}
	if err != nil {
		return fmt.Errorf("gitrepo: repository %s is not readable: %w", r.ID, err)
	}
	return nil
}

func canOpen(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return f.Close()
}

// ForEachRef runs for-each-ref with args and returns its output. git lists a
// ref it cannot open as no ref and still exits 0, so an unreadable refs
// directory would read as an empty list: the output only counts when the
// repository is Readable, whatever it lists.
func (r *Repo) ForEachRef(ctx context.Context, args ...string) ([]byte, error) {
	out, _, err := r.forEachRef(ctx, args)
	return out, err
}

// ForEveryRef is ForEachRef for a caller who must not miss a ref: one git
// calls broken, which ForEachRef leaves out, is an error.
func (r *Repo) ForEveryRef(ctx context.Context, args ...string) ([]byte, error) {
	out, said, err := r.forEachRef(ctx, args)
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(strings.TrimSpace(said), "\n") {
		if line != "" && !notThere.MatchString(line) {
			return nil, fmt.Errorf("repository %s: git for-each-ref: %s", r.ID, line)
		}
	}
	return out, nil
}

func (r *Repo) forEachRef(ctx context.Context, args []string) (out []byte, said string, err error) {
	out, said, err = r.run(ctx, nil, nil, append([]string{"for-each-ref"}, args...)...)
	if err == nil {
		err = r.Readable()
	}
	if err != nil {
		return nil, "", err
	}
	return out, said, nil
}

// RefSHA is the object a full ref points at, or "" when there is no such ref.
// for-each-ref matches by prefix (refs/heads/a also lists refs/heads/a/b), so
// only the exact name counts. It lists an unreadable ref as no ref, so a
// miss is checked with Readable.
func (r *Repo) RefSHA(ctx context.Context, ref string) (string, error) {
	out, err := r.Run(ctx, nil, "for-each-ref", "--format=%(objectname) %(refname)", "--", ref)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if sha, name, ok := strings.Cut(line, " "); ok && name == ref {
			return sha, nil
		}
	}
	return "", r.Readable()
}

// Entry is one entry of a tree.
type Entry struct {
	Mode string // e.g. 100644, 040000, 160000
	Type string // blob, tree or commit
	SHA  string
	Size int64  // blobs only; -1 otherwise
	Path string // relative to the listed tree
}

// Name is the last segment of Path.
func (e Entry) Name() string { return e.Path[strings.LastIndexByte(e.Path, '/')+1:] }

// IsFile reports a regular or executable file (not a symlink, not a gitlink).
func (e Entry) IsFile() bool { return e.Mode == "100644" || e.Mode == "100755" }

// Lookup returns the entry at path in commit's tree. ok is false when the
// path is not there. An empty path is the root tree itself.
func (r *Repo) Lookup(ctx context.Context, commit, path string) (Entry, bool, error) {
	if path == "" {
		out, err := r.Run(ctx, nil, "rev-parse", "--verify", "--quiet", commit+"^{tree}")
		if err != nil {
			return Entry{}, false, r.Fault(err)
		}
		return Entry{Mode: "040000", Type: "tree", SHA: strings.TrimSpace(string(out)), Size: -1}, true, nil
	}
	out, err := r.Run(ctx, nil, "ls-tree", "-l", "-z", "--full-tree", commit, "--", path)
	if err != nil {
		return Entry{}, false, err
	}
	entries := parseTree(out)
	for _, e := range entries {
		if e.Path == path {
			return e, true, nil
		}
	}
	return Entry{}, false, nil
}

// List lists the tree tree (a tree sha or <commit>:<path>). Recursive lists
// every file below it, gitlinks included, and no trees, as JGit's recursive
// TreeWalk does.
func (r *Repo) List(ctx context.Context, tree string, recursive bool) ([]Entry, error) {
	args := []string{"ls-tree", "-l", "-z", "--full-tree"}
	if recursive {
		args = append(args, "-r")
	}
	out, err := r.Run(ctx, nil, append(args, tree)...)
	if err != nil {
		return nil, err
	}
	return parseTree(out), nil
}

// parseTree reads `git ls-tree -l -z`: "<mode> <type> <sha> <size>\t<path>\0".
func parseTree(out []byte) []Entry {
	var entries []Entry
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		meta, path, ok := bytes.Cut(rec, []byte{'\t'})
		if !ok {
			continue
		}
		f := strings.Fields(string(meta))
		if len(f) < 4 {
			continue
		}
		e := Entry{Mode: f[0], Type: f[1], SHA: f[2], Size: -1, Path: string(path)}
		if f[3] != "-" {
			fmt.Sscan(f[3], &e.Size)
		}
		entries = append(entries, e)
	}
	return entries
}

// Cat returns the content of object sha, at most max bytes; tooBig reports a
// larger object, whose content is then not read.
func (r *Repo) Cat(ctx context.Context, sha string, size, max int64) (data []byte, tooBig bool, err error) {
	if max > 0 && size > max {
		return nil, true, nil
	}
	out, err := r.Run(ctx, nil, "cat-file", "blob", sha)
	if err != nil {
		return nil, false, err
	}
	return out, false, nil
}
