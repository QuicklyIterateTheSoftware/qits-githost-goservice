package tagsgc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
)

// BaselinePins is the API's answer, as docs/openapi.yml has it.
type BaselinePins = apigen.BaselinePins

// baselines is the root directory that holds a repository's references to its
// test baselines: .baselines/<path>.ref (qits-3013).
const baselines = ".baselines"

// maxReference is more than a reference's one line ever needs.
const maxReference = 256

// reference is a .ref file, as `qits artifacts baselines` writes it.
var reference = regexp.MustCompile(`^sha256:([0-9a-f]{64}) (0|[1-9][0-9]{0,17})\n?$`)

// UnreadError is a repository, ref, tree or .ref file that could not be read,
// so the list of baselines would miss some.
type UnreadError struct{ err error }

func (e *UnreadError) Error() string { return e.err.Error() }

func (e *UnreadError) Unwrap() error { return e.err }

// Detail is the error as one line for the caller.
func (e *UnreadError) Detail() string { return oneLine(e.err.Error()) }

// Baselines are the test baselines to keep (qits-5380): each one a .ref file
// names in the tree of a branch, or of a tag that the tag rule keeps. Age
// alone keeps no release here. Whoever deletes trusts this list, so anything
// unread is an UnreadError and no list. Any other error is a database that
// could not list the repositories.
func (c *Collector) Baselines(ctx context.Context, pinned map[string]bool) (BaselinePins, error) {
	start := c.now()
	j, err := c.judge(ctx, pinned, true)
	if err != nil {
		return BaselinePins{}, err
	}
	if len(j.unread) > 0 {
		var errs []error
		for _, u := range j.unread {
			errs = append(errs, fmt.Errorf("%s: could not read its tags or gitlinks: %w", u.name, u.err))
		}
		return BaselinePins{}, &UnreadError{errors.Join(errs...)}
	}
	if !j.plan.Sweep {
		return BaselinePins{}, &UnreadError{j.plan.Err}
	}
	stray, err := c.strays(j)
	if err != nil {
		return BaselinePins{}, &UnreadError{err}
	}
	found := map[string]bool{}
	refs := 0
	for i, x := range append(j.rows, stray...) {
		dropped := map[string]string{}
		if i < len(j.reads) {
			dropped = droppedTags(j.reads[i], j.plan.Verdicts[x.repo.ID])
		}
		n, err := readBaselines(ctx, x.bare, dropped, found)
		if err != nil {
			return BaselinePins{}, &UnreadError{fmt.Errorf("%s: %w", x.name, err)}
		}
		refs += n
	}
	blobs := slices.AppendSeq(make([]string, 0, len(found)), maps.Keys(found))
	slices.Sort(blobs)
	c.Log.Info("baseline pins", "repositories", len(j.rows)+len(stray), "refs", refs, "blobs", len(blobs), "took", c.now().Sub(start))
	return BaselinePins{GeneratedAt: start.UTC().Truncate(time.Millisecond), Refs: int32(refs), Blobs: blobs}, nil
}

// strays are the repositories on disk that no row names. The tag rule judges
// none of their tags, so all of them stay.
func (c *Collector) strays(j judgement) ([]row, error) {
	ids, _, err := c.Repos.List()
	if err != nil {
		return nil, fmt.Errorf("could not list the repositories on disk: %w", err)
	}
	known := map[string]bool{}
	for _, x := range j.rows {
		known[x.repo.ID] = true
	}
	var out []row
	for _, id := range ids {
		if known[id] {
			continue
		}
		bare, err := c.Repos.Open(id)
		if err != nil {
			c.Log.Error("baseline pins could not read a repository", "repository", id, "error", err)
			return nil, fmt.Errorf("%s: %w", id, gitrepo.ErrUnreadable)
		}
		if bare != nil { // else deleted since it was listed
			out = append(out, row{name: id, bare: bare})
		}
	}
	return out, nil
}

// droppedTags are the refs of the tags nothing keeps, each with the object it
// was judged at.
func droppedTags(read Read, v Verdicts) map[string]string {
	objects := map[string]string{}
	for _, t := range read.Tags {
		objects[t.Name] = t.Object
	}
	out := map[string]string{}
	for _, name := range v.Deleted {
		out["refs/tags/"+name] = objects[name]
	}
	return out
}

// readBaselines adds to found what the .ref files of a repository's kept refs
// name, and answers how many refs those are.
func readBaselines(ctx context.Context, repo *gitrepo.Repo, dropped map[string]string, found map[string]bool) (int, error) {
	tips, refs, err := keptTips(ctx, repo, dropped)
	if err != nil {
		return 0, fmt.Errorf("could not list its branches and tags: %w", err)
	}
	trees, err := baselineTrees(ctx, repo, tips)
	if err != nil {
		return 0, err
	}
	files, err := referenceFiles(ctx, repo, trees)
	if err != nil {
		return 0, err
	}
	err = readEach(ctx, repo, maxReference, "", files, func(_ item, data []byte) error {
		m := reference.FindSubmatch(data)
		if m == nil {
			return errors.New("it is not one line `sha256:<64 hex> <bytes>`")
		}
		found[string(m[1])] = true
		return nil
	})
	return refs, err
}

// item is an object to read, and what it is called in an error.
type item struct{ sha, name string }

// keptTips are the distinct objects of a repository's kept refs, and how many
// refs those are. Only a tag still at the object it was judged at is dropped:
// one made or moved since is kept.
//
// The refs are listed twice, because git reads them one after the other. A
// merge that deletes its branch while git lists can hide the commit from one
// list (main read before, the branch after). The second list then has it.
func keptTips(ctx context.Context, repo *gitrepo.Repo, dropped map[string]string) ([]item, int, error) {
	refs, tips := map[string]bool{}, newItems()
	for range 2 {
		out, err := repo.ForEveryRef(ctx, "--format=%(refname) %(objectname) %(objecttype) %(*objecttype)", "refs/heads", "refs/tags")
		if err != nil {
			return nil, 0, err
		}
		for line := range strings.Lines(string(out)) {
			f := strings.Fields(line)
			ref, sha := f[0], f[1]
			if dropped[ref] == sha || f[len(f)-1] == "blob" { // a tag of a file has no tree
				continue
			}
			refs[ref] = true
			tips.add(sha, ref)
		}
	}
	return tips.list, len(refs), nil
}

// baselineTrees are the distinct .baselines directories of the tips.
func baselineTrees(ctx context.Context, repo *gitrepo.Repo, tips []item) ([]item, error) {
	trees := newItems()
	err := readEach(ctx, repo, math.MaxInt64, "^{tree}", tips, func(tip item, data []byte) error {
		mode, sha, err := treeEntry(data, baselines)
		switch {
		case err != nil:
			return err
		case mode == "":
		case mode != "40000":
			return fmt.Errorf("its %s is not a directory", baselines)
		default:
			trees.add(sha, tip.name)
		}
		return nil
	})
	return trees.list, err
}

// referenceFiles are the distinct .ref files of the .baselines directories.
func referenceFiles(ctx context.Context, repo *gitrepo.Repo, trees []item) ([]item, error) {
	files := newItems()
	for _, tree := range trees {
		out, err := repo.Run(ctx, nil, "ls-tree", "-r", "-z", tree.sha)
		if err != nil {
			return nil, fmt.Errorf("could not read %s of %s: %w", baselines, tree.name, err)
		}
		for rec := range bytes.SplitSeq(out, []byte{0}) {
			meta, path, _ := bytes.Cut(rec, []byte{'\t'})
			if f := bytes.Fields(meta); len(f) == 3 && bytes.HasSuffix(path, []byte(".ref")) && !files.seen[string(f[2])] {
				files.add(string(f[2]), tree.name+":"+baselines+"/"+string(path))
			}
		}
	}
	return files.list, nil
}

// items are distinct objects, each by the first name it was met under.
type items struct {
	list []item
	seen map[string]bool
}

func newItems() *items { return &items{seen: map[string]bool{}} }

func (i *items) add(sha, name string) {
	if !i.seen[sha] {
		i.seen[sha] = true
		i.list = append(i.list, item{sha, name})
	}
}

// readEach reads the objects through one git process and names in its error
// the one that failed. suffix peels each; max is the most bytes one may have.
func readEach(ctx context.Context, repo *gitrepo.Repo, max int64, suffix string, list []item, fn func(it item, data []byte) error) error {
	asked := make([]string, len(list))
	for i, it := range list {
		asked[i] = it.sha + suffix
	}
	done := 0
	err := repo.EachBlobUpTo(ctx, max, asked, func(_ string, data []byte) error {
		if err := fn(list[done], data); err != nil {
			return err
		}
		done++
		return nil
	})
	if err != nil && done < len(list) {
		return fmt.Errorf("could not read %s (%s): %w", list[done].name, list[done].sha, err)
	}
	return err
}

// treeEntry finds a name in a raw tree object: `<mode> <name>\0<20 bytes>`
// each. The mode is "" when the name is not there.
func treeEntry(data []byte, name string) (mode, sha string, err error) {
	for len(data) > 0 {
		head, rest, ok := bytes.Cut(data, []byte{0})
		m, n, spaced := bytes.Cut(head, []byte{' '})
		if !ok || !spaced || len(rest) < 20 {
			return "", "", errors.New("its tree is malformed")
		}
		if string(n) == name {
			return string(m), fmt.Sprintf("%x", rest[:20]), nil
		}
		data = rest[20:]
	}
	return "", "", nil
}
