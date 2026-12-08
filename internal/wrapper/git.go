package wrapper

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
)

// MaxFileBytes bounds a file this package reads out of a repository.
const MaxFileBytes = 1 << 20

// ErrNoBranch is a branch with no commit to read or to commit onto.
var ErrNoBranch = errors.New("wrapper: the branch has no commit")

// ErrMoved is a wrapper commit that lost the race for its branch on every
// attempt: another writer kept moving it.
var ErrMoved = errors.New("wrapper: the branch kept moving under the commit")

// ErrNotAFile is a path that names something other than a file.
var ErrNotAFile = errors.New("wrapper: the path is not a file")

// ErrPath is a tree path this package does not hand to git (SafePath).
var ErrPath = errors.New("wrapper: not a path this host writes")

// ErrTooLarge is a file larger than MaxFileBytes.
var ErrTooLarge = errors.New("wrapper: the file is too large")

// Ident is who the commits this package writes belong to.
type Ident struct {
	Name  string
	Email string
}

// line is the ident line git stores. Angle brackets and line breaks are
// dropped: git cannot store them in an ident.
func (p Ident) line(at time.Time) string {
	clean := func(s string) string {
		return strings.Map(func(r rune) rune {
			if r == '<' || r == '>' || r == '\n' || r == '\r' || r == 0 {
				return -1
			}
			return r
		}, strings.TrimSpace(s))
	}
	return fmt.Sprintf("%s <%s> %d %s", clean(p.Name), clean(p.Email), at.Unix(), at.Format("-0700"))
}

// Tip is the commit a branch points at, or "" when it has none.
func Tip(ctx context.Context, repo *gitrepo.Repo, branch string) (string, error) {
	return repo.RefSHA(ctx, "refs/heads/"+branch)
}

// ReadFile returns the file at path in commit: ok is false when there is
// none. A directory, a gitlink or a symlink at path is ErrNotAFile; a file
// larger than MaxFileBytes is ErrTooLarge.
func ReadFile(ctx context.Context, repo *gitrepo.Repo, commit, path string) ([]byte, bool, error) {
	out, err := repo.Run(ctx, nil, "ls-tree", "-z", "--full-tree", commit, "--", path)
	if err != nil {
		return nil, false, err
	}
	for _, rec := range strings.Split(string(out), "\x00") {
		meta, p, ok := strings.Cut(rec, "\t")
		if !ok || p != path {
			continue
		}
		f := strings.Fields(meta)
		if len(f) != 3 || (f[0] != "100644" && f[0] != "100755") {
			return nil, false, fmt.Errorf("%w: %s", ErrNotAFile, path)
		}
		size, err := repo.Run(ctx, nil, "cat-file", "-s", f[2])
		if err != nil {
			return nil, false, err
		}
		if n, _ := strconv.Atoi(strings.TrimSpace(string(size))); n > MaxFileBytes {
			return nil, false, fmt.Errorf("%w: %s is larger than %d bytes", ErrTooLarge, path, MaxFileBytes)
		}
		blob, err := repo.Run(ctx, nil, "cat-file", "blob", f[2])
		return blob, err == nil, err
	}
	return nil, false, nil
}

// GitlinkAt is the commit a gitlink at path in commit pins, or "".
func GitlinkAt(ctx context.Context, repo *gitrepo.Repo, commit, path string) (string, error) {
	out, err := repo.Run(ctx, nil, "ls-tree", "-z", "--full-tree", commit, "--", path)
	if err != nil {
		return "", err
	}
	for _, rec := range strings.Split(string(out), "\x00") {
		meta, p, ok := strings.Cut(rec, "\t")
		if f := strings.Fields(meta); ok && p == path && len(f) == 3 && f[0] == "160000" {
			return f[2], nil
		}
	}
	return "", nil
}

// Gitmodules is the wrapper's .gitmodules at branch: "" when the branch has
// no such file. The commit it was read at comes with it ("" for no branch).
func Gitmodules(ctx context.Context, repo *gitrepo.Repo, branch string) (content, commit string, err error) {
	tip, err := Tip(ctx, repo, branch)
	if err != nil || tip == "" {
		return "", "", err
	}
	raw, _, err := ReadFile(ctx, repo, tip, GitmodulesPath)
	if err != nil {
		return "", tip, err
	}
	return string(raw), tip, nil
}

// Writer makes the commits on a wrapper's branch.
type Writer struct {
	Ident Ident
	// Announcer hears of each ref this writer moves; nil announces nothing.
	Announcer *events.Announcer
	// Attempts is how many lost races one commit rides out; 0 means 3.
	Attempts int
	// beforeUpdate runs between building a commit and moving the ref: the
	// tests move the branch there.
	beforeUpdate func(attempt int)
}

// Change is one wrapper commit: the .gitmodules text it writes, the gitlinks
// it pins (path -> commit), the paths it removes and its message. Amend gets
// the current .gitmodules ("" for none) and returns the next one.
type Change struct {
	Amend    func(content string) (string, error)
	Gitlinks map[string]string
	Removals []string
	Message  string
}

// Commit makes ch a commit on branch and moves the branch to it as a
// compare-and-swap with the tip the commit was built on. When another
// writer moved the branch meanwhile, it reads the new tip and builds the
// commit again, up to Attempts times, then answers ErrMoved. A change that
// leaves the tree as it is makes no commit: changed is false and sha is the
// tip. The move is announced as a push to addr would be.
func (w *Writer) Commit(ctx context.Context, repo *gitrepo.Repo, addr events.Address, branch string, ch Change) (sha string, changed bool, err error) {
	if !refrules.Complies(ch.Message, 1) {
		return "", false, fmt.Errorf("wrapper: %q matches no accepted commit message form", ch.Message)
	}
	for _, p := range ch.Removals {
		if !SafePath(p) {
			return "", false, fmt.Errorf("%w: %q", ErrPath, p)
		}
	}
	for p := range ch.Gitlinks {
		if !SafePath(p) {
			return "", false, fmt.Errorf("%w: %q", ErrPath, p)
		}
	}
	attempts := w.Attempts
	if attempts <= 0 {
		attempts = 3
	}
	ref := "refs/heads/" + branch
	for attempt := 1; attempt <= attempts; attempt++ {
		tip, err := repo.RefSHA(ctx, ref)
		if err != nil {
			return "", false, err
		}
		if tip == "" {
			return "", false, fmt.Errorf("%w: %s", ErrNoBranch, branch)
		}
		raw, _, err := ReadFile(ctx, repo, tip, GitmodulesPath)
		if err != nil {
			return "", false, err
		}
		next, err := ch.Amend(string(raw))
		if err != nil {
			return "", false, err
		}
		commit, err := w.build(ctx, repo, tip, []byte(next), ch)
		if err != nil {
			return "", false, err
		}
		if commit == "" {
			return tip, false, nil
		}
		if w.beforeUpdate != nil {
			w.beforeUpdate(attempt)
		}
		if _, err := repo.Run(ctx, nil, "update-ref", "-m", "qits-githost: "+refrules.FirstLine(ch.Message), ref, commit, tip); err != nil {
			now, rerr := repo.RefSHA(ctx, ref)
			if rerr == nil && now != tip {
				continue // lost the race: read the new tip and build again
			}
			return "", false, err
		}
		w.announce(ctx, repo, addr, ref, tip, commit)
		return commit, true, nil
	}
	return "", false, fmt.Errorf("%w: %s, %d attempts", ErrMoved, branch, attempts)
}

// CommitFile writes content as the regular file path in a commit on top of
// tip and moves ref from tip to it, a compare-and-swap: ErrMoved when ref
// is no longer at tip. A file that already holds content makes no commit:
// changed is false and sha is tip. The move is announced as a push to addr
// would be.
func (w *Writer) CommitFile(ctx context.Context, repo *gitrepo.Repo, addr events.Address, ref, tip, path string, content []byte, message string) (sha string, changed bool, err error) {
	if !refrules.Complies(message, 1) {
		return "", false, fmt.Errorf("wrapper: %q matches no accepted commit message form", message)
	}
	if !SafePath(path) {
		return "", false, fmt.Errorf("%w: %q", ErrPath, path)
	}
	dir, err := os.MkdirTemp("", "qits-file-")
	if err != nil {
		return "", false, err
	}
	defer os.RemoveAll(dir)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(dir, "index")}
	if _, err := repo.RunEnv(ctx, env, nil, "read-tree", tip); err != nil {
		return "", false, err
	}
	blob, err := hashObject(ctx, repo, "blob", content)
	if err != nil {
		return "", false, err
	}
	info := strings.NewReader("100644 " + blob + "\t" + path + "\x00")
	if _, err := repo.RunEnv(ctx, env, info, "update-index", "-z", "--add", "--replace", "--index-info"); err != nil {
		return "", false, err
	}
	out, err := repo.RunEnv(ctx, env, nil, "write-tree")
	if err != nil {
		return "", false, err
	}
	tree := strings.TrimSpace(string(out))
	before, err := repo.Run(ctx, nil, "rev-parse", "--verify", tip+"^{tree}")
	if err != nil {
		return "", false, err
	}
	if strings.TrimSpace(string(before)) == tree {
		return tip, false, nil
	}
	commit, err := writeCommit(ctx, repo, tree, []string{tip}, w.Ident, message)
	if err != nil {
		return "", false, err
	}
	if err := w.MoveRef(ctx, repo, addr, ref, tip, commit, message); err != nil {
		return "", false, err
	}
	return commit, true, nil
}

// MoveRef moves ref from old ("" to create it) to new, a compare-and-swap:
// ErrMoved when ref is not at old. The move is announced as a push to addr
// would be.
func (w *Writer) MoveRef(ctx context.Context, repo *gitrepo.Repo, addr events.Address, ref, old, new, reason string) error {
	expect := old
	if expect == "" {
		expect = gitrepo.ZeroSHA
	}
	if _, err := repo.Run(ctx, nil, "update-ref", "-m", "qits-githost: "+refrules.FirstLine(reason), ref, new, expect); err != nil {
		if now, rerr := repo.RefSHA(ctx, ref); rerr == nil && now != old {
			return fmt.Errorf("%w: %s", ErrMoved, ref)
		}
		return err
	}
	w.announce(ctx, repo, addr, ref, expect, new)
	return nil
}

// build writes the tree tip's tree becomes and a commit of it; it answers ""
// when the tree does not change.
func (w *Writer) build(ctx context.Context, repo *gitrepo.Repo, tip string, gitmodules []byte, ch Change) (string, error) {
	dir, err := os.MkdirTemp("", "qits-wrapper-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(dir, "index")}
	if _, err := repo.RunEnv(ctx, env, nil, "read-tree", tip); err != nil {
		return "", err
	}
	blob, err := hashObject(ctx, repo, "blob", gitmodules)
	if err != nil {
		return "", err
	}
	var info bytes.Buffer
	for _, path := range ch.Removals {
		fmt.Fprintf(&info, "0 %s\t%s\x00", gitrepo.ZeroSHA, path)
	}
	fmt.Fprintf(&info, "100644 %s\t%s\x00", blob, GitmodulesPath)
	paths := make([]string, 0, len(ch.Gitlinks))
	for p := range ch.Gitlinks {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		fmt.Fprintf(&info, "160000 %s\t%s\x00", ch.Gitlinks[p], p)
	}
	if _, err := repo.RunEnv(ctx, env, &info, "update-index", "-z", "--add", "--replace", "--index-info"); err != nil {
		return "", err
	}
	out, err := repo.RunEnv(ctx, env, nil, "write-tree")
	if err != nil {
		return "", err
	}
	tree := strings.TrimSpace(string(out))
	before, err := repo.Run(ctx, nil, "rev-parse", "--verify", tip+"^{tree}")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(string(before)) == tree {
		return "", nil
	}
	return writeCommit(ctx, repo, tree, []string{tip}, w.Ident, ch.Message)
}

func (w *Writer) announce(ctx context.Context, repo *gitrepo.Repo, addr events.Address, ref, old, new string) {
	if w.Announcer != nil {
		w.Announcer.Announce(ctx, repo, addr, []refrules.Command{{Old: old, New: new, Ref: ref}})
	}
}

func hashObject(ctx context.Context, repo *gitrepo.Repo, kind string, content []byte) (string, error) {
	out, err := repo.Run(ctx, bytes.NewReader(content), "hash-object", "-t", kind, "-w", "--stdin")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func writeCommit(ctx context.Context, repo *gitrepo.Repo, tree string, parents []string, who Ident, message string) (string, error) {
	var b strings.Builder
	b.WriteString("tree " + tree + "\n")
	for _, p := range parents {
		b.WriteString("parent " + p + "\n")
	}
	ident := who.line(time.Now())
	b.WriteString("author " + ident + "\ncommitter " + ident + "\n\n")
	b.WriteString(strings.TrimSuffix(message, "\n") + "\n")
	return hashObject(ctx, repo, "commit", []byte(b.String()))
}

// Seed makes the first commit of an empty repository from tree and points
// branch at it, only if the branch does not exist yet. The move is
// announced as a push to addr would be.
func (w *Writer) Seed(ctx context.Context, repo *gitrepo.Repo, addr events.Address, branch string, tree Tree, message string) (string, error) {
	if !refrules.Complies(message, 0) {
		return "", fmt.Errorf("wrapper: %q matches no accepted commit message form", message)
	}
	dir, err := os.MkdirTemp("", "qits-seed-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(dir, "index")}
	modes := map[string]string{}
	contents := map[string][]byte{}
	for p, data := range tree.Files {
		modes[p], contents[p] = "100644", data
	}
	for p, target := range tree.Links {
		if target == "" {
			return "", fmt.Errorf("%w: %q links to nothing", ErrPath, p)
		}
		modes[p], contents[p] = "120000", []byte(target)
	}
	paths := make([]string, 0, len(modes))
	for p := range modes {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var info bytes.Buffer
	for _, p := range paths {
		if !SafePath(p) {
			return "", fmt.Errorf("%w: %q", ErrPath, p)
		}
		blob, err := hashObject(ctx, repo, "blob", contents[p])
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&info, "%s %s\t%s\x00", modes[p], blob, p)
	}
	if _, err := repo.RunEnv(ctx, env, &info, "update-index", "-z", "--add", "--index-info"); err != nil {
		return "", err
	}
	out, err := repo.RunEnv(ctx, env, nil, "write-tree")
	if err != nil {
		return "", err
	}
	commit, err := writeCommit(ctx, repo, strings.TrimSpace(string(out)), nil, w.Ident, message)
	if err != nil {
		return "", err
	}
	ref := "refs/heads/" + branch
	if _, err := repo.Run(ctx, nil, "update-ref", "-m", "qits-githost: "+refrules.FirstLine(message), ref, commit, gitrepo.ZeroSHA); err != nil {
		return "", err
	}
	w.announce(ctx, repo, addr, ref, gitrepo.ZeroSHA, commit)
	return commit, nil
}
