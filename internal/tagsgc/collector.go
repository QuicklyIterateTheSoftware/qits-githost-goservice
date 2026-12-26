package tagsgc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/backup"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/forge"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
)

// batch is how many tags one push to a twin deletes.
const batch = 100

// The shapes of the API, as docs/openapi.yml has them.
type (
	Report     = apigen.TagCollectionReport
	DeletedTag = apigen.DeletedTag
	KeptTags   = apigen.KeptTags
)

func add(k *KeptTags, reason string) {
	switch reason {
	case Newest:
		k.Newest++
	case PinnedVersion:
		k.PinnedVersion++
	case Gitlink:
		k.Gitlink++
	case InFlight:
		k.InFlight++
	case Young:
		k.Young++
	}
}

// Collector deletes the release tags nothing keeps.
type Collector struct {
	Rows      *repositories.Rows
	Repos     *gitrepo.Store
	Git       *forge.Git
	Backups   *backup.Service
	Announcer *events.Announcer
	// KeepNewest release tags of a repository always stay; MinAge is the
	// youngest a tag may be to go.
	KeepNewest int
	MinAge     time.Duration
	// Now is the clock; time.Now when nil.
	Now func() time.Time
	Log *slog.Logger
}

type row struct {
	repo   repositories.Repository
	name   string
	twin   string
	branch string
	bare   *gitrepo.Repo
}

// Collect judges every repository's release tags against pinned and
// deletes, unless dryRun, the ones nothing keeps: on this host first, then
// on the twin. A repository that cannot be read sweeps nothing anywhere.
// Its error is a database that could not list the repositories.
func (c *Collector) Collect(ctx context.Context, pinned map[string]bool, dryRun bool) (Report, error) {
	j, err := c.judge(ctx, pinned, false)
	if err != nil {
		return Report{}, err
	}
	var kept KeptTags
	rep := Report{DryRun: dryRun, Deleted: []DeletedTag{}, Errors: []string{}, Repositories: int32(len(j.reads)), Examined: 0, Kept: kept}
	for _, u := range j.unread {
		rep.Errors = append(rep.Errors, u.name+": could not read its tags or gitlinks, so nothing was swept anywhere — its"+
			" gitlinks may be what keeps a release elsewhere: "+oneLine(u.err.Error()))
	}
	if len(rep.Errors) > 0 {
		c.Log.Warn("tag collection swept nothing: a repository could not be read", "errors", rep.Errors)
		return rep, nil
	}
	rows, reads, plan := j.rows, j.reads, j.plan
	if !plan.Sweep {
		rep.Errors = append(rep.Errors, plan.Error)
		c.Log.Warn("tag collection swept nothing: a repository's gitlinks could not be read", "errors", rep.Errors)
		return rep, nil
	}
	for i, read := range reads {
		v := plan.Verdicts[read.ID]
		rep.Examined += int32(len(v.Kept) + len(v.Deleted))
		for _, reason := range v.Kept {
			add(&rep.Kept, reason)
		}
		host := map[string]bool{}
		for _, t := range read.Tags {
			host[t.Name] = true
		}
		var res sweepResult
		c.Backups.Exclusively(read.ID, func() { res = c.sweep(ctx, rows[i], read, host, v, plan.Facts, dryRun) })
		rep.Examined += int32(res.twinOnly)
		for _, reason := range res.twinKept {
			add(&rep.Kept, reason)
		}
		rep.Deleted = append(rep.Deleted, res.deleted...)
		rep.Errors = append(rep.Errors, res.errors...)
	}
	mode := ""
	if dryRun {
		mode = " (dry run)"
	}
	c.Log.Info("tag collection"+mode, "repositories", rep.Repositories, "examined", rep.Examined, "deleted", len(rep.Deleted), "errors", len(rep.Errors))
	return rep, nil
}

// judgement is every repository as read, and the plan over all of them. There
// is no plan when a repository is unread.
type judgement struct {
	rows   []row
	reads  []Read
	unread []unread
	plan   Plan
}

// unread is a repository that could not be read, and why.
type unread struct {
	name string
	err  error
}

// judge reads every repository and plans what keeps each release tag; anyAge
// is Facts.AnyAge. Its error is a database that could not list the
// repositories.
func (c *Collector) judge(ctx context.Context, pinned map[string]bool, anyAge bool) (judgement, error) {
	all, err := c.Rows.List(ctx)
	if err != nil {
		return judgement{}, err
	}
	var j judgement
	inFlight := map[string]bool{}
	for _, r := range all {
		x := row{repo: r, name: r.ID, branch: "main"}
		if r.Name != nil && *r.Name != "" {
			x.name = *r.Name
		}
		if r.BackupURL != nil {
			x.twin = strings.TrimSpace(*r.BackupURL)
		}
		if r.MainBranch != nil && strings.TrimSpace(*r.MainBranch) != "" {
			x.branch = strings.TrimSpace(*r.MainBranch)
		}
		read, flying, err := c.read(ctx, &x)
		if err != nil {
			j.unread = append(j.unread, unread{x.name, err})
			continue
		}
		for k := range flying {
			inFlight[k] = true
		}
		j.rows = append(j.rows, x)
		j.reads = append(j.reads, read)
	}
	if len(j.unread) > 0 {
		return j, nil
	}
	base := Facts{Pinned: pinned, InFlight: inFlight, Now: c.now(), MinAge: c.MinAge, KeepNewest: c.KeepNewest, AnyAge: anyAge}
	byID := map[string]row{}
	for _, x := range j.rows {
		byID[x.repo.ID] = x
	}
	j.plan = MakePlan(j.reads, base, func(id, commit string) (map[string]bool, error) {
		return gitlinks(ctx, byID[id].bare, commit)
	})
	return j, nil
}

func (c *Collector) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// read reads a repository's tags, the gitlinks its main pins and its
// release tags in flight: those its main does not hold yet.
func (c *Collector) read(ctx context.Context, x *row) (Read, map[string]bool, error) {
	bare, err := c.Repos.Open(x.repo.ID)
	if err != nil {
		c.Log.Error("tag collection could not read a repository", "repository", x.repo.ID, "error", err)
		return Read{}, nil, gitrepo.ErrUnreadable
	}
	if x.bare = bare; x.bare == nil {
		return Read{}, nil, fmt.Errorf("the git host holds no repository %s", x.repo.ID)
	}
	if !gitrepo.BranchName(x.branch) {
		return Read{}, nil, fmt.Errorf("the main branch %q is not a branch name git takes", x.branch)
	}
	out, err := x.bare.Run(ctx, nil, "for-each-ref",
		"--format=%(refname:strip=2)%09%(objectname)%09%(objecttype)%09%(*objectname)%09%(creatordate:unix)", "refs/tags")
	if err != nil {
		return Read{}, nil, err
	}
	r := Read{ID: x.repo.ID, Name: x.name, MainGitlinks: map[string]bool{}}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 5 || f[0] == "" {
			continue
		}
		t := HostTag{Name: f[0], Object: f[1], Commit: f[1]}
		if f[2] == "tag" {
			t.Commit = f[3]
		}
		if sec, err := strconv.ParseInt(strings.TrimSpace(f[4]), 10, 64); err == nil {
			t.Created = time.Unix(sec, 0)
		}
		r.Tags = append(r.Tags, t)
	}
	mainRef := "refs/heads/" + x.branch
	main, err := x.bare.RefSHA(ctx, mainRef)
	if err != nil {
		return Read{}, nil, err
	}
	flying := map[string]bool{}
	if main == "" {
		// No main: nothing has been merged, so every release is in flight.
		for _, t := range r.Tags {
			flying[t.Name] = IsCalVer(t.Name)
		}
		return r, flying, nil
	}
	if r.MainGitlinks, err = gitlinks(ctx, x.bare, main); err != nil {
		return Read{}, nil, err
	}
	out, err = x.bare.Run(ctx, nil, "for-each-ref", "--no-merged="+main, "--format=%(refname:strip=2)", "refs/tags")
	if err != nil {
		return Read{}, nil, err
	}
	for _, name := range strings.Fields(string(out)) {
		if IsCalVer(name) {
			flying[name] = true
		}
	}
	return r, flying, nil
}

// gitlinks are the commits commit's tree pins as gitlinks.
func gitlinks(ctx context.Context, repo *gitrepo.Repo, commit string) (map[string]bool, error) {
	out, err := repo.Run(ctx, nil, "ls-tree", "-r", "-z", commit)
	if err != nil {
		return nil, err
	}
	links := map[string]bool{}
	for _, rec := range strings.Split(string(out), "\x00") {
		meta, _, ok := strings.Cut(rec, "\t")
		if f := strings.Fields(meta); ok && len(f) == 3 && f[0] == "160000" {
			links[f[2]] = true
		}
	}
	return links, nil
}

type sweepResult struct {
	deleted  []DeletedTag
	twinKept map[string]string
	twinOnly int
	errors   []string
}

// sweep deletes a repository's judged tags: on this host, then on its
// twin. A dry run deletes nothing and reports what would go.
func (c *Collector) sweep(ctx context.Context, x row, read Read, host map[string]bool, v Verdicts, f Facts, dryRun bool) sweepResult {
	var res sweepResult
	objects := map[string]string{}
	for _, t := range read.Tags {
		objects[t.Name] = t.Object
	}
	gone := map[string]bool{}
	if dryRun {
		for _, t := range v.Deleted {
			gone[t] = true
		}
	} else {
		gone = c.deleteOnHost(ctx, x, v.Deleted, objects, &res.errors)
	}
	sides := map[string]*DeletedTag{}
	for t := range gone {
		sides[t] = &DeletedTag{Repository: x.name, Tag: t, Host: true, Twin: false}
	}
	if x.twin != "" {
		twinTags, err := c.twinTags(ctx, x)
		if err != nil {
			res.errors = append(res.errors, x.name+": the backup twin could not be read: "+oneLine(err.Error()))
		} else {
			tv := JudgeTwin(twinTags, host, gone, f)
			res.twinKept = tv.Kept
			for _, t := range twinTags {
				if IsCalVer(t.Name) && !host[t.Name] {
					res.twinOnly++
				}
			}
			var twinGone map[string]bool
			if dryRun {
				twinGone = map[string]bool{}
				for t := range tv.Deleted {
					twinGone[t] = true
				}
			} else {
				twinGone = c.deleteOnTwin(ctx, x, tv.Deleted, &res.errors)
			}
			for t := range twinGone {
				d := sides[t]
				if d == nil {
					d = &DeletedTag{Repository: x.name, Tag: t, Host: false, Twin: false}
					sides[t] = d
				}
				d.Twin = true
			}
		}
	}
	names := make([]string, 0, len(sides))
	for t := range sides {
		names = append(names, t)
	}
	sort.Slice(names, func(i, j int) bool { return less(names[i], names[j]) })
	for _, t := range names {
		res.deleted = append(res.deleted, *sides[t])
	}
	return res
}

// deleteOnHost deletes tags from the bare, each only while it is still at
// the object judged, and announces each deletion.
func (c *Collector) deleteOnHost(ctx context.Context, x row, tags []string, objects map[string]string, errs *[]string) map[string]bool {
	gone := map[string]bool{}
	kept := 0
	var last error
	var moves []refrules.Command
	for _, t := range tags {
		ref := "refs/tags/" + t
		if err := x.bare.UpdateRef(ctx, "-m", "qits-githost: tag collection", "-d", ref, objects[t]); err != nil {
			kept++
			last = err
			continue
		}
		gone[t] = true
		moves = append(moves, refrules.Command{Old: objects[t], New: gitrepo.ZeroSHA, Ref: ref})
	}
	if len(moves) > 0 && c.Announcer != nil {
		c.Announcer.Announce(ctx, x.bare, events.Address{RepoID: x.repo.ID, ProjectID: x.repo.ProjectID, RepoName: x.name}, moves)
	}
	if kept > 0 {
		*errs = append(*errs, fmt.Sprintf("%s: the git host kept %d of %d tags it was asked to delete: %s", x.name, kept, len(tags), oneLine(last.Error())))
	}
	return gone
}

// twinTags lists the twin's tags.
func (c *Collector) twinTags(ctx context.Context, x row) ([]TwinTag, error) {
	refs, err := c.Git.LsRemoteForProject(ctx, x.repo.ProjectID, x.bare.Dir, x.twin, "refs/tags/*")
	if errors.Is(err, forge.ErrTarget) {
		return nil, errors.New("the stored backup url is not one this host pushes to")
	}
	if err != nil {
		return nil, err
	}
	var tags []TwinTag
	for ref, sha := range refs {
		name, ok := strings.CutPrefix(ref, "refs/tags/")
		if !ok || strings.HasSuffix(name, "^{}") {
			continue
		}
		commit := sha
		if peeled, ok := refs[ref+"^{}"]; ok {
			commit = peeled
		}
		tags = append(tags, TwinTag{Name: name, Object: sha, Commit: commit})
	}
	return tags, nil
}

// deleteOnTwin deletes tags from the twin in batches, each under a lease on
// the object judged, and answers the ones the twin confirmed.
func (c *Collector) deleteOnTwin(ctx context.Context, x row, tags map[string]string, errs *[]string) map[string]bool {
	names := make([]string, 0, len(tags))
	for t := range tags {
		names = append(names, t)
	}
	sort.Slice(names, func(i, j int) bool { return less(names[i], names[j]) })
	gone := map[string]bool{}
	for start := 0; start < len(names); start += batch {
		part := names[start:min(start+batch, len(names))]
		before := []string{"push", "--porcelain"}
		for _, t := range part {
			before = append(before, "--force-with-lease=refs/tags/"+t+":"+tags[t])
		}
		before = append(before, "--end-of-options")
		after := make([]string, 0, len(part))
		for _, t := range part {
			after = append(after, ":refs/tags/"+t)
		}
		out, err := c.Git.RunRemote(ctx, x.repo.ProjectID, x.bare.Dir, x.twin, before, after...)
		confirmed := confirmedDeletions(out)
		for t := range confirmed {
			gone[t] = true
		}
		if err != nil || len(confirmed) < len(part) {
			detail := out
			if err != nil {
				detail = err.Error()
			}
			*errs = append(*errs, fmt.Sprintf("%s: the backup twin kept %d of %d tags it was asked to delete: %s",
				x.name, len(part)-len(confirmed), len(part), oneLine(detail)))
		}
	}
	return gone
}

// confirmedDeletions reads `git push --porcelain` for the tags it deleted.
func confirmedDeletions(porcelain string) map[string]bool {
	gone := map[string]bool{}
	for _, line := range strings.Split(porcelain, "\n") {
		f := strings.Split(line, "\t")
		if len(f) >= 2 && f[0] == "-" && strings.HasPrefix(f[1], ":refs/tags/") {
			gone[strings.TrimPrefix(f[1], ":refs/tags/")] = true
		}
	}
	return gone
}
