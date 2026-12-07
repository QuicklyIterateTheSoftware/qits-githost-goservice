package archive

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

// The outcomes of an archive or unarchive.
const (
	Requested = "requested"
	Unchanged = "unchanged"
)

// Answer is what an archive or unarchive did (qits-projects'
// RepositoryArchiveDto).
type Answer struct {
	Outcome          string  `json:"outcome"`
	Archived         bool    `json:"archived"`
	Branch           *string `json:"branch"`
	Commit           *string `json:"commit"`
	ReleaseRequestID *string `json:"releaseRequestId"`
	QualifiedID      *string `json:"qualifiedId"`
	Detail           string  `json:"detail"`
}

// Request is the release request a branch was asked onto.
type Request struct {
	ID          string
	QualifiedID string
}

// ReleaseRequests asks for a branch of a repository to be released, as
// POST .../release-requests asks: it creates or joins the repository's open
// request. Release requests are qits-projects' (ReleaseRequests.ask).
type ReleaseRequests interface {
	// Available is nil when requests can be asked for now; else why not.
	Available(ctx context.Context) error
	Ask(ctx context.Context, repoID, branch, requester string) (Request, error)
}

// ErrNoReleaseRequests is the stand-in's answer: this host cannot ask
// qits-projects for a release request yet.
var ErrNoReleaseRequests = errors.New("this git host cannot ask for release requests yet (qits-3388); archive the repository through qits-projects")

// Unavailable is the stand-in for ReleaseRequests until this host can ask
// qits-projects for release requests: every archive answers 503 before it
// writes anything.
type Unavailable struct{}

// Available answers ErrNoReleaseRequests.
func (Unavailable) Available(context.Context) error { return ErrNoReleaseRequests }

// Ask answers ErrNoReleaseRequests.
func (Unavailable) Ask(context.Context, string, string, string) (Request, error) {
	return Request{}, ErrNoReleaseRequests
}

// Failure is an archive that did not happen: an HTTP status, an error code
// and a sentence.
type Failure struct {
	Status int
	Code   string
	Detail string
}

func (f *Failure) Error() string { return f.Detail }

func failure(status int, code, detail string) error { return &Failure{status, code, detail} }

// Service archives and unarchives repositories.
type Service struct {
	Rows     *repositories.Rows
	Repos    *gitrepo.Store
	Writer   *wrapper.Writer
	Requests ReleaseRequests
	Log      *slog.Logger
}

// Apply asks for repository.archived to be set (archive) or removed in
// id's configuration (qits-projects' RepositoryArchive.apply). main is
// read; when it already says what was asked nothing happens (Unchanged).
// Otherwise the branch archive/<name> (or unarchive/<name>) is created at
// main, or fast-forwarded to it, the edit committed onto it as
// "chore(platform): <verb> <name>", and the branch asked onto the
// repository's release request (Requested). A refused edit writes nothing,
// and neither does an edit whose release request cannot be asked for.
func (s *Service) Apply(ctx context.Context, row repositories.Repository, archive bool, requester string) (Answer, error) {
	verb := "unarchive"
	if archive {
		verb = "archive"
	}
	repo := s.Repos.Open(row.ID)
	if repo == nil {
		return Answer{}, failure(http.StatusNotFound, "no-such-repository", "The git host holds no repository "+row.ID+".")
	}
	main := "main"
	if row.MainBranch != nil && strings.TrimSpace(*row.MainBranch) != "" {
		main = strings.TrimSpace(*row.MainBranch)
	}
	if !gitrepo.BranchName(main) {
		return Answer{}, failure(http.StatusConflict, "bad-main-branch", "The main branch "+main+" is not a branch name git takes.")
	}
	mainRef := "refs/heads/" + main
	mainTip, err := repo.RefSHA(ctx, mainRef)
	if err != nil {
		return Answer{}, err
	}
	if mainTip == "" {
		return Answer{}, failure(http.StatusBadGateway, "no-main", "Could not read the tree at "+mainRef+": the git host has no "+main+".")
	}
	edit, err := s.edit(ctx, repo, mainTip, archive)
	if err != nil {
		return Answer{}, err
	}
	if !edit.Changed {
		says := "does not say repository.archived: true"
		if archive {
			says = "says repository.archived: true"
		}
		return Answer{Outcome: Unchanged, Archived: archive, Detail: "main already " + says + "; nothing was opened."}, nil
	}
	// Before anything is written: the branch is of no use without its
	// release request.
	if err := s.Requests.Available(ctx); err != nil {
		return Answer{}, failure(http.StatusServiceUnavailable, "release-requests-unavailable", err.Error())
	}
	if row.Name == nil || !wrapper.Segment(*row.Name) {
		return Answer{}, failure(http.StatusConflict, "no-name", "Repository "+row.ID+" has no registered name, so there is no "+verb+
			"/<name> branch to write the edit on.")
	}
	branch := verb + "/" + *row.Name
	ref := "refs/heads/" + branch
	addr := events.Address{RepoID: row.ID, ProjectID: row.ProjectID, RepoName: *row.Name}
	tip, err := s.branchAt(ctx, repo, addr, ref, branch, main, mainTip)
	if err != nil {
		return Answer{}, err
	}
	commit := tip
	atTip, err := s.edit(ctx, repo, tip, archive)
	if err != nil {
		return Answer{}, err
	}
	if atTip.Changed {
		commit, _, err = s.Writer.CommitFile(ctx, repo, addr, ref, tip, Path, []byte(atTip.Content), "chore(platform): "+verb+" "+*row.Name)
		if errors.Is(err, wrapper.ErrMoved) {
			return Answer{}, failure(http.StatusConflict, "branch-moved", "Could not commit the edit onto "+branch+": the branch moved meanwhile; ask again.")
		}
		if err != nil {
			return Answer{}, err
		}
	} else {
		s.Log.Info(verb+": the branch already carries the edit; committing nothing", "repository", row.ID, "branch", branch, "at", tip)
	}
	req, err := s.Requests.Ask(ctx, row.ID, branch, requester)
	if err != nil {
		return Answer{}, failure(http.StatusBadGateway, "release-request-failed", branch+" carries the edit at "+commit+
			", but the release request could not be asked for: "+err.Error())
	}
	s.Log.Info(verb+" requested", "repository", row.ID, "branch", branch, "commit", commit, "release request", req.QualifiedID)
	return Answer{Outcome: Requested, Archived: archive, Branch: &branch, Commit: &commit, ReleaseRequestID: &req.ID,
		QualifiedID: &req.QualifiedID,
		Detail:      branch + " carries the edit and is a source of " + req.QualifiedID + "; repository.archived changes when that request releases."}, nil
}

// edit is the edit at commit; an unsafe one is a 422.
func (s *Service) edit(ctx context.Context, repo *gitrepo.Repo, commit string, archive bool) (Edit, error) {
	raw, found, err := wrapper.ReadFile(ctx, repo, commit, Path)
	switch {
	case errors.Is(err, wrapper.ErrNotAFile), errors.Is(err, wrapper.ErrTooLarge):
		return Edit{}, failure(http.StatusUnprocessableEntity, RefusedCode, (&Refused{err.Error()}).Error())
	case err != nil:
		return Edit{}, err
	}
	e, err := Apply(string(raw), found, archive)
	if IsRefused(err) {
		return Edit{}, failure(http.StatusUnprocessableEntity, RefusedCode, err.Error())
	}
	return e, err
}

// branchAt is the branch's tip once it holds main: created at main when it
// does not exist, fast-forwarded when main is ahead of it. A branch that
// diverged from main is a 409 (qits-projects merges main into it; this
// host does not merge for it).
func (s *Service) branchAt(ctx context.Context, repo *gitrepo.Repo, addr events.Address, ref, branch, main, mainTip string) (string, error) {
	tip, err := repo.RefSHA(ctx, ref)
	if err != nil {
		return "", err
	}
	moved := failure(http.StatusConflict, "branch-moved", "Could not create or update "+branch+": the branch moved meanwhile; ask again.")
	if tip == "" {
		if err := s.Writer.MoveRef(ctx, repo, addr, ref, "", mainTip, "chore(platform): start "+branch); err != nil {
			if errors.Is(err, wrapper.ErrMoved) {
				return "", moved
			}
			return "", err
		}
		return mainTip, nil
	}
	if ancestor(ctx, repo, mainTip, tip) {
		return tip, nil
	}
	if ancestor(ctx, repo, tip, mainTip) {
		if err := s.Writer.MoveRef(ctx, repo, addr, ref, tip, mainTip, "chore(platform): bring "+branch+" up to date with "+main); err != nil {
			if errors.Is(err, wrapper.ErrMoved) {
				return "", moved
			}
			return "", err
		}
		return mainTip, nil
	}
	return "", failure(http.StatusConflict, "branch-diverged", fmt.Sprintf("%s exists and has diverged from %s; delete the branch"+
		" or bring it up to date with %s, and ask again.", branch, main, main))
}

// ancestor reports whether a is an ancestor of b (or b itself).
func ancestor(ctx context.Context, repo *gitrepo.Repo, a, b string) bool {
	_, err := repo.Run(ctx, nil, "merge-base", "--is-ancestor", a, b)
	return err == nil
}
