package refs

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
)

// This file is the git plumbing the primitives are built from. Everything is
// the git CLI against the bare repository, and nothing here needs a feature
// newer than git 2.39.

// odb runs git in one repository with extra environment: a scratch object
// directory, a temporary index file, or both.
type odb struct {
	repo *gitrepo.Repo
	env  []string
}

func (o *odb) run(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	var in io.Reader
	if stdin != nil {
		in = bytes.NewReader(stdin)
	}
	return o.repo.RunEnv(ctx, o.env, in, args...)
}

func (o *odb) with(env ...string) *odb {
	return &odb{repo: o.repo, env: append(slices.Clone(o.env), env...)}
}

// scratch is a quarantine for the objects a write makes: git writes them
// into a directory of their own and reads the repository's objects as an
// alternate. A write that fails discards the directory, so nothing it made
// lands. One that succeeds moves the objects into the repository before any
// ref names them.
type scratch struct {
	objects string // the repository's own objects directory
	dir     string
}

func newScratch(repo *gitrepo.Repo) (*odb, *scratch, error) {
	root, err := filepath.Abs(repo.Dir)
	if err != nil {
		return nil, nil, err
	}
	objects := filepath.Join(root, "objects")
	dir, err := os.MkdirTemp(objects, "incoming-qits-")
	if err != nil {
		return nil, nil, err
	}
	o := &odb{repo: repo, env: []string{
		"GIT_OBJECT_DIRECTORY=" + dir,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + objects,
	}}
	return o, &scratch{objects: objects, dir: dir}, nil
}

// discard removes the scratch directory and whatever is still in it.
func (s *scratch) discard() { _ = os.RemoveAll(s.dir) }

// migrate moves every object file into the repository. An object the
// repository already has stays where it is. Pack indexes move last, so a
// reader never sees an index without its pack.
func (s *scratch) migrate() error {
	var files []string
	err := filepath.WalkDir(s.dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !e.IsDir() {
			rel, err := filepath.Rel(s.dir, path)
			if err != nil {
				return err
			}
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		return err
	}
	sort.SliceStable(files, func(i, j int) bool {
		return !strings.HasSuffix(files[i], ".idx") && strings.HasSuffix(files[j], ".idx")
	})
	for _, rel := range files {
		dest := filepath.Join(s.objects, rel)
		if _, err := os.Stat(dest); err == nil {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		if err := os.Rename(filepath.Join(s.dir, rel), dest); err != nil {
			return err
		}
	}
	return nil
}

// person is who a commit or a tag this host writes is signed by.
type person struct {
	name  string
	email string
}

// line is the ident line git stores: "Name <email> 1700000000 +0100".
func (p person) line(at time.Time) string {
	return fmt.Sprintf("%s <%s> %d %s", p.name, p.email, at.Unix(), at.Format("-0700"))
}

// identPart drops what git cannot store in an ident: angle brackets and
// line breaks.
func identPart(s string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '<', '>', '\n', '\r', 0:
			return -1
		}
		return r
	}, strings.TrimSpace(s))
}

// withNewline ends s with a newline, as JGit's builders do.
func withNewline(s string) string {
	if strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}

// hashObject writes an object of kind from its raw content and returns its id.
func hashObject(ctx context.Context, o *odb, kind string, content []byte) (string, error) {
	out, err := o.run(ctx, content, "hash-object", "-t", kind, "-w", "--stdin")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// writeCommit writes a commit with author and committer p, now.
func writeCommit(ctx context.Context, o *odb, tree string, parents []string, p person, message string) (string, error) {
	var b strings.Builder
	b.WriteString("tree " + tree + "\n")
	for _, parent := range parents {
		b.WriteString("parent " + parent + "\n")
	}
	ident := p.line(time.Now())
	b.WriteString("author " + ident + "\n")
	b.WriteString("committer " + ident + "\n\n")
	b.WriteString(withNewline(message))
	return hashObject(ctx, o, "commit", []byte(b.String()))
}

// writeTag writes an annotated tag of commit, tagged by p now.
func writeTag(ctx context.Context, o *odb, commit, name string, p person, message string) (string, error) {
	body := "object " + commit + "\ntype commit\ntag " + name + "\ntagger " + p.line(time.Now()) + "\n\n" + withNewline(message)
	return hashObject(ctx, o, "tag", []byte(body))
}

// writeBlobs writes each content as a blob and returns path -> blob id.
// One git process writes them all.
func writeBlobs(ctx context.Context, o *odb, files map[string][]byte) (map[string]string, error) {
	blobs := map[string]string{}
	if len(files) == 0 {
		return blobs, nil
	}
	dir, err := os.MkdirTemp("", "qits-blobs-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	paths := sortedKeys(files)
	var list strings.Builder
	for i, path := range paths {
		name := filepath.Join(dir, fmt.Sprint(i))
		if err := os.WriteFile(name, files[path], 0o600); err != nil {
			return nil, err
		}
		list.WriteString(name + "\n")
	}
	out, err := o.run(ctx, []byte(list.String()), "hash-object", "-w", "--no-filters", "--stdin-paths")
	if err != nil {
		return nil, err
	}
	ids := strings.Fields(string(out))
	if len(ids) != len(paths) {
		return nil, fmt.Errorf("hash-object wrote %d blobs for %d files", len(ids), len(paths))
	}
	for i, path := range paths {
		blobs[path] = ids[i]
	}
	return blobs, nil
}

// editTree returns tree with the edits applied, built in a temporary index:
// blobs are files already written (path -> blob id), gitlinks are submodule
// pins (path -> commit id of another repository) and deletions are paths to
// remove. A file keeps an executable bit it already had; anything else is a
// regular file. Deleting a path the tree does not hold is not an error.
func editTree(ctx context.Context, o *odb, tree string, blobs, gitlinks map[string]string, deletions []string) (string, error) {
	dir, err := os.MkdirTemp("", "qits-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	w := o.with("GIT_INDEX_FILE=" + filepath.Join(dir, "index"))
	if _, err := w.run(ctx, nil, "read-tree", tree); err != nil {
		return "", err
	}
	executable := map[string]bool{}
	if len(blobs) > 0 {
		out, err := w.run(ctx, nil, append([]string{"ls-files", "-s", "-z", "--"}, sortedKeys(blobs)...)...)
		if err != nil {
			return "", err
		}
		for _, rec := range strings.Split(string(out), "\x00") {
			meta, path, ok := strings.Cut(rec, "\t")
			if ok && strings.HasPrefix(meta, "100755 ") {
				executable[path] = true
			}
		}
	}
	var info bytes.Buffer
	for _, path := range sortedKeys(blobs) {
		mode := "100644"
		if executable[path] {
			mode = "100755"
		}
		fmt.Fprintf(&info, "%s %s\t%s\x00", mode, blobs[path], path)
	}
	for _, path := range sortedKeys(gitlinks) {
		fmt.Fprintf(&info, "160000 %s\t%s\x00", gitlinks[path], path)
	}
	for _, path := range deletions {
		fmt.Fprintf(&info, "0 %s\t%s\x00", gitrepo.ZeroSHA, path)
	}
	if info.Len() > 0 {
		if _, err := w.run(ctx, info.Bytes(), "update-index", "-z", "--add", "--replace", "--index-info"); err != nil {
			return "", err
		}
	}
	out, err := w.run(ctx, nil, "write-tree")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// entry is one tree entry at a path.
type entry struct {
	mode string
	sha  string
}

func (e *entry) isGitlink() bool { return e != nil && e.mode == "160000" }
func (e *entry) isFile() bool    { return e != nil && (e.mode == "100644" || e.mode == "100755") }

// lookup returns the entry at path in commit's tree, or nil when there is
// none. A directory is not an entry here, as a recursive tree walk only
// ever names what is in one.
func lookup(ctx context.Context, o *odb, commit, path string) (*entry, error) {
	out, err := o.run(ctx, nil, "ls-tree", "-z", "--full-tree", commit, "--", path)
	if err != nil {
		return nil, err
	}
	for _, rec := range strings.Split(string(out), "\x00") {
		meta, p, ok := strings.Cut(rec, "\t")
		if !ok || p != path {
			continue
		}
		f := strings.Fields(meta)
		if len(f) != 3 || f[1] == "tree" {
			return nil, nil
		}
		return &entry{mode: f[0], sha: f[2]}, nil
	}
	return nil, nil
}

// mergeResult is what one pairwise merge came to.
type mergeResult struct {
	tree  string
	clean bool
	// unmerged are the paths the merge could not decide, sorted.
	unmerged []string
	// base is each unmerged path's entry in the merge base (the virtual
	// base, when there were several), or nil where it had none.
	base map[string]*entry
}

// mergeTree merges two commits as the recursive merger does: the merge base
// is computed from their history, and renames are not detected. attributes
// is a gitattributes file the merge reads, or "".
func mergeTree(ctx context.Context, o *odb, attributes, ours, theirs string) (mergeResult, error) {
	args := []string{"-c", "merge.renames=false", "-c", "merge.conflictStyle=merge"}
	if attributes != "" {
		args = append(args, "-c", "core.attributesFile="+attributes)
	}
	args = append(args, "merge-tree", "--write-tree", "-z", "--no-messages", "--allow-unrelated-histories", ours, theirs)
	out, err := o.run(ctx, nil, args...)
	clean := err == nil
	if err != nil && gitrepo.ExitCode(err) != 1 {
		return mergeResult{}, err
	}
	res := mergeResult{clean: clean, base: map[string]*entry{}}
	seen := map[string]bool{}
	for i, rec := range strings.Split(string(out), "\x00") {
		if i == 0 {
			res.tree = strings.TrimSpace(rec)
			continue
		}
		meta, path, ok := strings.Cut(rec, "\t")
		if !ok {
			continue
		}
		f := strings.Fields(meta)
		if len(f) != 3 {
			continue
		}
		if !seen[path] {
			seen[path] = true
			res.unmerged = append(res.unmerged, path)
		}
		if f[2] == "1" {
			res.base[path] = &entry{mode: f[0], sha: f[1]}
		}
	}
	if res.tree == "" {
		return mergeResult{}, fmt.Errorf("git merge-tree wrote no tree")
	}
	sort.Strings(res.unmerged)
	return res, nil
}

// isAncestor reports whether commit a is reachable from commit b.
func isAncestor(ctx context.Context, o *odb, a, b string) (bool, error) {
	_, err := o.run(ctx, nil, "merge-base", "--is-ancestor", a, b)
	if err == nil {
		return true, nil
	}
	if gitrepo.ExitCode(err) == 1 {
		return false, nil
	}
	return false, err
}

// resolve resolves rev (a ref, a short ref name or a sha) to an object id
// without peeling. ok is false when rev names nothing; a git or disk fault
// is an error. A full sha resolves to itself whether or not the object is
// here, as in JGit.
func resolve(ctx context.Context, o *odb, rev string) (string, bool, error) {
	if rev == "" || strings.HasPrefix(rev, "-") {
		return "", false, nil
	}
	out, err := o.run(ctx, nil, "rev-parse", "--verify", "--quiet", "--end-of-options", rev)
	if err != nil {
		return "", false, o.repo.Fault(err)
	}
	return strings.TrimSpace(string(out)), true, nil
}

// What an object id turned out to name.
type objectKind int

const (
	isCommit objectKind = iota
	isMissing
	isNotCommit
)

// commitOf peels sha to the commit it names. A tag peels to its commit. A
// git or disk fault is an error, never isMissing or isNotCommit.
func commitOf(ctx context.Context, o *odb, sha string) (string, objectKind, error) {
	if _, err := o.run(ctx, nil, "cat-file", "-e", sha); err != nil {
		if fault := o.repo.Fault(err); fault != nil {
			return "", 0, fault
		}
		return "", isMissing, nil
	}
	out, err := o.run(ctx, nil, "rev-parse", "--verify", "--quiet", sha+"^{commit}")
	if err != nil {
		if fault := o.repo.Fault(err); fault != nil {
			return "", 0, fault
		}
		return "", isNotCommit, nil
	}
	return strings.TrimSpace(string(out)), isCommit, nil
}

// treeOf is a commit's tree.
func treeOf(ctx context.Context, o *odb, commit string) (string, error) {
	out, err := o.run(ctx, nil, "rev-parse", "--verify", commit+"^{tree}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// parentsOf is a commit's parents, in order; never nil.
func parentsOf(ctx context.Context, o *odb, commit string) ([]string, error) {
	out, err := o.run(ctx, nil, "rev-list", "--parents", "-n", "1", commit)
	if err != nil {
		return nil, err
	}
	f := strings.Fields(string(out))
	if len(f) == 0 {
		return nil, fmt.Errorf("no commit %s", commit)
	}
	return append([]string{}, f[1:]...), nil
}

// exactRef is what the full ref name points at, or "" when there is no
// such ref. Unlike a for-each-ref pattern, refs/heads/a never matches
// refs/heads/a/b.
func exactRef(ctx context.Context, repo *gitrepo.Repo, ref string) (string, error) {
	return repo.RefSHA(ctx, ref)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
