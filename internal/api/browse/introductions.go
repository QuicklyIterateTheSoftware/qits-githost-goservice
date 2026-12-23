package browse

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
)

// The introductions read (qits-3721): which commit added each API
// operation to a pact file. A consumer's pact v4 file names the operation
// of each interaction at comments.references.qits-call.operationId (the
// platform's pact tooling writes it, whatever the framework); the commit
// that introduced an operation is the newest commit in the file's history
// whose version records it while none of its parents' does. Its subject
// names the work item (`feat(qits-1): ...`), so a report of an operation
// one app makes and the other does not can say who added it and why.
//
// The history is the file's simplified history, as `git log -- <path>`
// walks it: a merge that only brought a branch's commit in is skipped, so
// the commit named is the one on the branch, with its own subject.

// The caps of an introductions read.
const (
	// MaxIntroductionCommits is how many commits of the file's history one
	// read walks. An operation older than that is answered untraced.
	MaxIntroductionCommits = 300
	// MaxIntroductionOperations is how many operationId parameters one read
	// takes.
	MaxIntroductionOperations = 500
	// maxPactBytes is the largest version of the file read; a larger one
	// counts as recording nothing.
	maxPactBytes = 32 << 20
	// introductionChunk is how many commits are read at a time, so a read
	// whose operations are all found early stops early.
	introductionChunk = 25
)

// operationRule is what an operationId parameter may be.
var operationRule = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,199}$`)

// The shapes of the API, as docs/openapi.yml has them.
type (
	introductionsResponse = apigen.Introductions
	introduction          = apigen.Introduction
)

// historyCommit is one commit of the file's simplified history.
type historyCommit struct {
	hash, short, author, email, date, subject string
	parents                                   []string
}

// introductions answers which commit introduced each asked operation (every
// operation the file records, when none is asked) into the pact file at
// path, as of rev (the default branch when none).
func (a *api) introductions(ctx context.Context, call apigen.FindIntroductionsCall) (none apigen.FindIntroductionsAnswer, _ error) {
	const what = "find the introductions"
	asked := call.OperationID()
	if len(asked) > MaxIntroductionOperations {
		return none, badRequest("at most " + strconv.Itoa(MaxIntroductionOperations) + " operationId parameters")
	}
	for _, op := range asked {
		if !operationRule.MatchString(op) {
			return none, badRequest("operationId must match " + operationRule.String())
		}
	}
	path := call.Path()
	o, e, err := a.entry(ctx, call.RepoID(), call.Rev(), path, what)
	if err != nil {
		return none, err
	}
	tip, _, err := o.repo.ResolveCommit(ctx, o.rev)
	if err != nil {
		return none, app.Fault(what, err)
	}
	at, err := readOperations(ctx, o.repo, []string{e.SHA})
	if err != nil {
		return none, app.Fault(what, err)
	}
	recorded, parsed := at[e.SHA]
	if !parsed {
		return apigen.FindIntroductions422(errorBody{Error: "not-a-pact"}), nil
	}
	answer := introductionsResponse{RepositoryID: o.repo.ID, Rev: o.rev, CommitSha: tip, Path: path,
		Introductions: []introduction{}, Absent: []string{}, Untraced: []string{},
		Truncated: false}
	pending := map[string]bool{}
	if len(asked) == 0 {
		for op := range recorded {
			pending[op] = true
		}
	}
	for _, op := range asked {
		if recorded[op] {
			pending[op] = true
		} else if !slices.Contains(answer.Absent, op) {
			answer.Absent = append(answer.Absent, op)
		}
	}
	found, truncated, err := trace(ctx, o.repo, tip, path, pending)
	if err != nil {
		return none, app.Fault(what, err)
	}
	answer.Truncated = truncated
	for op := range pending {
		if c, ok := found[op]; ok {
			ids := qualifiedIDs(c.subject)
			if refrules.Classify(c.subject, len(c.parents)) != "SUBJECT" || ids == nil {
				ids = []string{}
			}
			answer.Introductions = append(answer.Introductions, introduction{OperationID: op, Hash: c.hash, ShortHash: c.short,
				Subject: c.subject, AuthorName: c.author, AuthorEmail: c.email, Date: c.date, QualifiedIds: ids})
		} else {
			answer.Untraced = append(answer.Untraced, op)
		}
	}
	slices.SortFunc(answer.Introductions, func(x, y introduction) int { return strings.Compare(x.OperationID, y.OperationID) })
	slices.Sort(answer.Absent)
	slices.Sort(answer.Untraced)
	return apigen.FindIntroductions200(answer), nil
}

// trace walks path's simplified history from tip, newest first, and finds
// for each pending operation the newest commit whose version of the file
// records it while no parent's version does.
func trace(ctx context.Context, repo *gitrepo.Repo, tip, path string, pending map[string]bool) (map[string]historyCommit, bool, error) {
	found := map[string]historyCommit{}
	if len(pending) == 0 {
		return found, false, nil
	}
	out, err := repo.Run(ctx, nil, "log", "--topo-order", "--parents",
		"--format=%x1e%H%x1f%h%x1f%P%x1f%an%x1f%ae%x1f%cI%x1f%s",
		"-n", strconv.Itoa(MaxIntroductionCommits+1), tip, "--", path)
	if err != nil {
		return nil, false, err
	}
	var commits []historyCommit
	for _, block := range strings.Split(string(out), "\x1e") {
		f := strings.SplitN(strings.TrimRight(block, "\n"), "\x1f", 7)
		if len(f) != 7 {
			continue
		}
		commits = append(commits, historyCommit{hash: f[0], short: f[1], parents: strings.Fields(f[2]),
			author: f[3], email: f[4], date: f[5], subject: refrules.FirstLine(f[6])})
	}
	truncated := len(commits) > MaxIntroductionCommits
	if truncated {
		commits = commits[:MaxIntroductionCommits]
	}
	ops := map[string]map[string]bool{} // by blob sha; nil for a version that records nothing
	left := len(pending)
	for start := 0; start < len(commits) && left > 0; start += introductionChunk {
		chunk := commits[start:min(start+introductionChunk, len(commits))]
		var revs []string
		for _, c := range chunk {
			revs = append(revs, c.hash)
			revs = append(revs, c.parents...)
		}
		blobs, err := blobsAt(ctx, repo, revs, path)
		if err != nil {
			return nil, false, err
		}
		var unread []string
		for _, b := range blobs {
			if _, ok := ops[b]; !ok && b != "" && !slices.Contains(unread, b) {
				unread = append(unread, b)
			}
		}
		read, err := readOperations(ctx, repo, unread)
		if err != nil {
			return nil, false, err
		}
		for _, b := range unread {
			ops[b] = read[b]
		}
		for _, c := range chunk {
			mine := ops[blobs[c.hash]]
			for op := range pending {
				if _, done := found[op]; done || !mine[op] {
					continue
				}
				inParent := false
				for _, p := range c.parents {
					if ops[blobs[p]][op] {
						inParent = true
						break
					}
				}
				if !inParent {
					found[op] = c
					left--
				}
			}
		}
	}
	return found, truncated, nil
}

// blobsAt is the blob path names at each commit of revs, "" where the
// commit holds no such file.
func blobsAt(ctx context.Context, repo *gitrepo.Repo, revs []string, path string) (map[string]string, error) {
	var in bytes.Buffer
	for _, rev := range revs {
		in.WriteString(rev + ":" + path + "\n")
	}
	out, err := repo.Run(ctx, &in, "cat-file", "--batch-check")
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	blobs := map[string]string{}
	for i, rev := range revs {
		if i < len(lines) {
			if f := strings.Fields(lines[i]); len(f) == 3 && f[1] == "blob" {
				blobs[rev] = f[0]
				continue
			}
		}
		blobs[rev] = ""
	}
	return blobs, nil
}

// readOperations reads each blob as a pact file: the operationIds its
// interactions record. A blob that is too large or is no pact is left out
// of the answer.
func readOperations(ctx context.Context, repo *gitrepo.Repo, blobs []string) (map[string]map[string]bool, error) {
	got := map[string]map[string]bool{}
	err := repo.EachBlob(ctx, blobs, func(sha string, data []byte) error {
		if len(data) > maxPactBytes {
			return nil
		}
		if ops, ok := pactOperations(data); ok {
			got[sha] = ops
		}
		return nil
	})
	return got, err
}

// pactOperations reads a pact v4 file's interactions'
// comments.references.qits-call.operationId. ok is false when the content
// is not a JSON object with an interactions array.
func pactOperations(data []byte) (map[string]bool, bool) {
	var doc struct {
		Interactions []struct {
			Comments struct {
				References struct {
					Call struct {
						OperationID any `json:"operationId"`
					} `json:"qits-call"`
				} `json:"references"`
			} `json:"comments"`
		} `json:"interactions"`
	}
	if err := json.Unmarshal(data, &doc); err != nil || doc.Interactions == nil {
		return nil, false
	}
	ops := map[string]bool{}
	for _, i := range doc.Interactions {
		if op, ok := i.Comments.References.Call.OperationID.(string); ok && strings.TrimSpace(op) != "" {
			ops[op] = true
		}
	}
	return ops, true
}
