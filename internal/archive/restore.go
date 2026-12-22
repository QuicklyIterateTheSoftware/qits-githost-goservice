package archive

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/forge"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/names"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

// TwinSource reads a deleted repository's backup twin for a restore
// (qits-4315). ForgeTwins is the one the service runs with.
type TwinSource interface {
	// Probe lists the twin at url: the branch its HEAD names ("" when it
	// names none) and its branches. Its error is git's refusal.
	Probe(ctx context.Context, projectID, url string) (head string, branches []string, err error)
	// Fetch copies every branch and every tag of the twin at url into the
	// bare repository at gitDir.
	Fetch(ctx context.Context, projectID, gitDir, url string) error
}

// ForgeTwins is TwinSource over the forge's git: the backup's own plumbing,
// so the twin is read with the credential the sign-in terminal stored, or
// through the project's egress route with the service's bearer when the
// project declares one (forge.Git.RunRemote). It is an import into a bare
// of this host, not a push to it: no receive hook runs, no commit subject
// is checked and no ref move is announced.
type ForgeTwins struct {
	Git *forge.Git
	// FetchTimeout bounds the fetch of the whole history; zero is ten
	// minutes. The probe keeps the forge's own timeout.
	FetchTimeout time.Duration
}

// Probe runs `git ls-remote --symref` against the twin.
func (f *ForgeTwins) Probe(ctx context.Context, projectID, url string) (string, []string, error) {
	out, err := f.Git.RunRemote(ctx, projectID, "", url, []string{"ls-remote", "--symref", "--end-of-options"})
	if err != nil {
		return "", nil, err
	}
	head, branches := parseListing(out)
	return head, branches, nil
}

// Fetch runs `git fetch` of refs/heads/* and refs/tags/* into gitDir.
func (f *ForgeTwins) Fetch(ctx context.Context, projectID, gitDir, url string) error {
	git := *f.Git
	git.Timeout = f.FetchTimeout
	if git.Timeout <= 0 {
		git.Timeout = 10 * time.Minute
	}
	_, err := git.RunRemote(ctx, projectID, gitDir, url,
		[]string{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--end-of-options"},
		"+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*")
	return err
}

// parseListing reads `ls-remote --symref`: "ref: refs/heads/<b>\tHEAD" names
// HEAD's branch, "<sha>\trefs/heads/<b>" a branch.
func parseListing(out string) (head string, branches []string) {
	for _, line := range strings.Split(out, "\n") {
		left, ref, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if !ok {
			continue
		}
		if target, sym := strings.CutPrefix(left, "ref: "); sym {
			if ref == "HEAD" {
				head = strings.TrimPrefix(target, "refs/heads/")
			}
			continue
		}
		if b, isBranch := strings.CutPrefix(ref, "refs/heads/"); isBranch && b != "" {
			branches = append(branches, b)
		}
	}
	slices.Sort(branches)
	return head, branches
}

// RestoreRequest is a restore as the door hands it over.
type RestoreRequest struct {
	Project repositories.Project
	// Name is the repository's name before it was deleted, never archived_….
	Name string
	// URL is the backup twin; "" derives ../<Name>.git from the wrapper's
	// backup url.
	URL       string
	Component *string
	Archetype *string
}

// Restore brings a deleted repository back from its backup twin straight
// into the archive (qits-4315): a new bare with every branch and tag of the
// twin, its HEAD branch as main, and a row archived as archived_<name>. It
// writes no wrapper entry and asks for no release.
//
// It refuses, with nothing written: a name that is not a plain repository
// name or already starts with archived_ (400), a reserved name (400), a name
// a repository of the project still answers to (409 still-present: archive
// that one instead), backups switched off (409 backups-disabled), no twin
// url to derive (409 no-backup-url), a url not on the wrapper's forge (400
// backup-url-refused), no twin that answers with a branch (404 no-twin). A
// row already at archived_<name> is answered as it stands (created false).
//
// The order keeps a failure from leaving a half-registered row: the twin is
// probed; the bare is made and filled; the twin is renamed to
// archived_<name> (skipped when it already is); then the row is written in
// one transaction. A failure before the row removes the bare again. Then
// RepositoryArchived goes out, as an archive publishes it.
func (s *Service) Restore(ctx context.Context, req RestoreRequest) (repositories.Repository, bool, error) {
	var none repositories.Repository
	name := strings.TrimSpace(req.Name)
	if strings.HasPrefix(name, names.ArchivedPrefix) {
		return none, false, failure(http.StatusBadRequest, "bad-request",
			"name is the repository's name before it was deleted, without the "+names.ArchivedPrefix+" prefix: "+strings.TrimPrefix(name, names.ArchivedPrefix)+".")
	}
	archivedName, err := names.ArchivedNameFor(name)
	if err != nil {
		return none, false, failure(http.StatusBadRequest, "bad-request",
			"name must be 1 to 64 letters, digits and dashes, starting with a letter or a digit: "+err.Error())
	}
	if req.Component != nil && !wrapper.Segment(*req.Component) {
		return none, false, failure(http.StatusBadRequest, "bad-request", "component must be 1 to 64 letters, digits and dashes, starting with a letter or a digit")
	}
	if a := req.Archetype; a != nil {
		upper := strings.ToUpper(*a)
		a, req.Archetype = &upper, &upper
		switch {
		case !repositories.ValidArchetype(*a):
			return none, false, failure(http.StatusBadRequest, "bad-request", "archetype must be null or one of "+strings.Join(repositories.Archetypes, ", "))
		case !repositories.Member(a):
			return none, false, failure(http.StatusBadRequest, "bad-request",
				"Archetype "+*a+" is not a component of a project, so a repository cannot be restored with it.")
		}
	}
	p := req.Project
	if why := repositories.ReservedName(p.Slug, name); why != "" {
		return none, false, failure(http.StatusBadRequest, "reserved-name", why)
	}

	if id, held, err := s.Names.Resolve(ctx, p.ID, name); err != nil {
		return none, false, err
	} else if held {
		return none, false, failure(http.StatusConflict, "still-present",
			fmt.Sprintf("%s is still here (repository %s); there is nothing to restore. To retire it, archive it instead (qits repositories archive --repository %s).", name, id, name))
	}
	if row, ok, err := s.archivedRow(ctx, p.ID, archivedName); err != nil || ok {
		return row, false, err
	}

	if !s.BackupsEnabled {
		return none, false, failure(http.StatusConflict, "backups-disabled",
			"Backups are switched off on this host (QITS_GITHOST_BACKUP_ENABLED=false), so there is no backup twin to restore "+name+" from.")
	}
	if s.Twins == nil {
		return none, false, failure(http.StatusServiceUnavailable, "forge-unavailable",
			"This host has no forge configured to read backup twins with; cannot restore "+name+".")
	}
	candidates, err := s.twinCandidates(ctx, p.ID, name, archivedName, req.URL)
	if err != nil {
		return none, false, err
	}
	twin, head, err := s.reachTwin(ctx, p.ID, name, candidates)
	if err != nil {
		return none, false, err
	}
	if s.BackupRenamer == nil {
		if _, _, _, isGH := ParseGitHubHTTPS(twin); isGH {
			return none, false, failure(http.StatusServiceUnavailable, "backup-twin-rename-unavailable",
				"No GitHub backup twin renamer is configured; cannot restore "+name+" into the archive.")
		}
	}

	id := repositories.NewID()
	repo, err := s.Repos.Create(ctx, id, head)
	if err != nil {
		return none, false, err
	}
	undo := func() {
		if _, err := s.Repos.Delete(id); err != nil {
			s.log().Error("could not remove the bare of a restore that failed", "repository", id, "error", err)
		}
	}
	if err := s.Twins.Fetch(ctx, p.ID, repo.Dir, twin); err != nil {
		undo()
		return none, false, upstreamFailure("twin-fetch-failed", "Could not fetch "+twin, err)
	}
	if tip, err := repo.RefSHA(ctx, "refs/heads/"+head); err != nil || tip == "" {
		undo()
		if err == nil {
			err = errors.New("the fetch brought no refs/heads/" + head)
		}
		return none, false, upstreamFailure("twin-fetch-failed", "Could not fetch "+twin, err)
	}

	backupURL := twin
	if s.BackupRenamer != nil {
		renamed, err := s.BackupRenamer.Rename(ctx, p.ID, twin, archivedName)
		if err != nil {
			undo()
			return none, false, upstreamFailure("backup-twin-rename-failed",
				fmt.Sprintf("Failed to rename backup twin %s to %s", twin, archivedName), err)
		}
		backupURL = renamed
	}

	at := s.now().UTC()
	in := repositories.Input{ProjectID: p.ID, ProjectSlug: p.Slug, Name: &archivedName, MainBranch: &head,
		Archetype: req.Archetype, Component: req.Component, BackupURL: &backupURL}
	switch err := s.Rows.CreateArchived(ctx, id, in, at); {
	case errors.Is(err, repositories.ErrNameTaken):
		// Another restore of the same name won the race: answer its row.
		undo()
		row, ok, err := s.archivedRow(ctx, p.ID, archivedName)
		if err == nil && !ok {
			err = failure(http.StatusConflict, "name-taken", "The name '"+archivedName+"' is taken in this project.")
		}
		return row, false, err
	case err != nil:
		undo()
		return none, false, err
	}
	row, err := s.Rows.Get(ctx, id)
	if err != nil {
		return none, false, err
	}
	s.announceArchived(ctx, row, name, archivedName, at)
	s.log().Info("repository restored into the archive", "repository", id, "name", archivedName, "twin", twin, "backupUrl", backupURL)
	return row, true, nil
}

// archivedRow is the row answering to archivedName in the project, if any.
func (s *Service) archivedRow(ctx context.Context, projectID, archivedName string) (repositories.Repository, bool, error) {
	id, held, err := s.Names.Resolve(ctx, projectID, archivedName)
	if err != nil || !held {
		return repositories.Repository{}, false, err
	}
	row, err := s.Rows.Get(ctx, id)
	if err != nil {
		return repositories.Repository{}, false, err
	}
	return row, true, nil
}

// twinCandidates are the urls a restore tries, in order: the given url, or
// ../<name>.git folded against the wrapper's backup url, then its
// archived_<name> sibling (a twin an earlier archive already renamed). A
// given url is checked as adopt checks one (wrapper.BackupTarget): on the
// wrapper's forge, under its organisation, plain.
func (s *Service) twinCandidates(ctx context.Context, projectID, name, archivedName, given string) ([]string, error) {
	rows, err := s.Rows.ListProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	wrapperURL := ""
	if wr := wrapper.WrapperOf(rows); wr != nil && wr.BackupURL != nil {
		wrapperURL = strings.TrimSpace(*wr.BackupURL)
	}
	given = strings.TrimSpace(given)
	if given == "" && wrapperURL == "" {
		return nil, failure(http.StatusConflict, "no-backup-url",
			"The project's wrapper has no backup url to derive the twin of "+name+" from; give the twin's url.")
	}
	entry := given
	if entry == "" {
		entry = "../" + name + ".git"
	}
	target, warning, err := wrapper.BackupTarget(wrapperURL, entry)
	switch {
	case err != nil:
		return nil, failure(http.StatusBadRequest, "backup-url-refused", "url refused: "+err.Error())
	case target == "" && given == "":
		return nil, failure(http.StatusConflict, "no-backup-url", "No backup twin can be derived for "+name+": "+warning)
	case target == "" && warning != "":
		return nil, failure(http.StatusBadRequest, "backup-url-refused", "url refused: "+warning)
	case target == "":
		return nil, failure(http.StatusBadRequest, "backup-url-refused", "url refused: the url is relative and the wrapper has no backup url to fold it against.")
	}
	out := []string{target}
	dir, base := target[:strings.LastIndexByte(target, '/')+1], wrapper.Base(target)
	if stem, git := strings.CutSuffix(base, ".git"); stem == name {
		suffix := ""
		if git {
			suffix = ".git"
		}
		out = append(out, dir+archivedName+suffix)
	}
	return out, nil
}

// reachTwin is the first candidate that answers with a branch, and the
// branch to make main: the twin's HEAD branch, else main, else the first.
func (s *Service) reachTwin(ctx context.Context, projectID, name string, candidates []string) (string, string, error) {
	var tried []string
	for _, u := range candidates {
		head, branches, err := s.Twins.Probe(ctx, projectID, u)
		var f *forge.Failure
		switch {
		case errors.As(err, &f):
			tried = append(tried, u+" ("+forge.FirstErrorLine(f)+")")
			continue
		case errors.Is(err, forge.ErrTarget):
			tried = append(tried, u+" (not a url this host reads a twin from)")
			continue
		case err != nil:
			tried = append(tried, u+" ("+err.Error()+")")
			continue
		}
		branches = slices.DeleteFunc(branches, func(b string) bool { return !gitrepo.BranchName(b) })
		if len(branches) == 0 {
			tried = append(tried, u+" (answers, but holds no branch)")
			continue
		}
		switch {
		case slices.Contains(branches, head):
		case slices.Contains(branches, defaultMainBranch):
			head = defaultMainBranch
		default:
			head = branches[0]
		}
		return u, head, nil
	}
	return "", "", failure(http.StatusNotFound, "no-twin",
		"No backup twin of "+name+" answers with a branch. Tried: "+strings.Join(tried, "; ")+".")
}
