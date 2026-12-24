// Package archive orchestrates catalog-level repository archiving and
// unarchiving (epic qits-3743).
package archive

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/names"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

// Domain event names published on archive and unarchive.
const (
	ArchivedEvent   = "RepositoryArchived"
	UnarchivedEvent = "RepositoryUnarchived"
	RenamedEvent    = "RepositoryRenamed"
)

const (
	defaultMainBranch = "main"
	deploymentsYML    = ".config/qits/deployments.yml"
	releaseYML        = ".config/qits/release.yml"
)

// closedReleaseStates are qits-release states that do not block archiving.
var closedReleaseStates = map[string]bool{
	"FINALIZED": true,
	"REJECTED":  true,
	"WITHDRAWN": true,
	"OBSOLETE":  true,
}

// openWrapperReleaseStates are the qits-release states in which a wrapper
// release request still folds its branches. An archive/* branch carried by
// such a request is the base the next archive branch is cut from.
var openWrapperReleaseStates = map[string]bool{
	"QUEUED":         true,
	"PENDING":        true,
	"FOLDED":         true,
	"CONFLICTED":     true,
	"SOURCE_MISSING": true,
	"REJECTED":       true,
	"READY":          true,
	"FAILED":         true,
}

const archiveBranchPrefix = "archive/"

// Answer is what the archive and unarchive doors answer (matching
// qits-projects' RepositoryArchiveDto and the qits CLI).
type Answer struct {
	Outcome         apigen.RepositoryArchiveOutcome
	Archived        bool
	PreviousName    *string
	Name            *string
	Purged          bool
	RemovedPackages *int
	Branch          *string
	Commit          *string
	QualifiedID     *string
	Detail          string
}

// Failure is an archive or unarchive refusal or upstream failure carrying an
// HTTP status, an error code and a human-readable detail.
type Failure struct {
	Status int
	Code   string
	Detail string
}

func (f *Failure) Error() string { return f.Detail }

func failure(status int, code, detail string) error { return &Failure{status, code, detail} }

func upstreamFailure(code, prefix string, err error) error {
	status := http.StatusBadGateway
	if errors.Is(err, ErrUnconfigured) {
		status = http.StatusServiceUnavailable
	}
	return failure(status, code, prefix+": "+err.Error())
}

// Service archives and unarchives repositories in the catalog.
type Service struct {
	Rows          *repositories.Rows
	Names         *names.Index
	Repos         *gitrepo.Store
	Writer        *wrapper.Writer
	Announcer     *events.Announcer
	Deployments   DeploymentActiveCheck
	Releases      ReleaseRequests
	Blockers      ArchiveBlockersCheck
	Artifacts     ArtifactsPurge
	BackupRenamer BackupTwinRenamer
	// Twins reads a deleted repository's backup twin for Restore; nil
	// refuses a restore (503).
	Twins TwinSource
	// BackupsEnabled is the backup switch; off, Restore has no twin to read.
	BackupsEnabled bool
	Log            *slog.Logger
	Now            func() time.Time

	// wrapperLocks serialises the wrapper removal per wrapper repository id,
	// so two archives in one project cut their branches one after the other.
	// The zero value is ready to use.
	wrapperLocksMu sync.Mutex
	wrapperLocks   map[string]*sync.Mutex
}

// lockWrapper takes the per-wrapper lock for wrapperID and returns its unlock.
func (s *Service) lockWrapper(wrapperID string) func() {
	s.wrapperLocksMu.Lock()
	if s.wrapperLocks == nil {
		s.wrapperLocks = map[string]*sync.Mutex{}
	}
	mu, ok := s.wrapperLocks[wrapperID]
	if !ok {
		mu = &sync.Mutex{}
		s.wrapperLocks[wrapperID] = mu
	}
	s.wrapperLocksMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

type wrapperRemoval struct {
	branch      string
	commit      string
	qualifiedID string
}

type archivedPayload struct {
	ProjectID    string `json:"projectId"`
	RepositoryID string `json:"repositoryId"`
	OldName      string `json:"oldName"`
	NewName      string `json:"newName"`
	ArchivedAt   string `json:"archivedAt"`
}

type unarchivedPayload struct {
	ProjectID    string `json:"projectId"`
	RepositoryID string `json:"repositoryId"`
	OldName      string `json:"oldName"`
	NewName      string `json:"newName"`
	UnarchivedAt string `json:"unarchivedAt"`
}

type renamedPayload struct {
	ProjectID    string  `json:"projectId"`
	RepositoryID string  `json:"repositoryId"`
	OldName      *string `json:"oldName,omitempty"`
	NewName      string  `json:"newName"`
	RenamedAt    string  `json:"renamedAt"`
}

// Archive archives row in the catalog, optionally purging published artifacts first.
//
// Pre-checks (collected completely before refusing with 409; upstream failures
// fail closed with 502/503):
//  1. Refuse PROJECT (wrapper) and AGENT_CONFIG repositories.
//  2. If already archived: 409 when purge is true, 200 unchanged when false.
//  3. Derive archived_<name> and check availability in the project.
//  4. qits-deployments active deployments and pending deployment requests, in the repository's project.
//  5. qits-release open release requests (state not in FINALIZED/REJECTED/WITHDRAWN/OBSOLETE).
//  6. qits-maintenance live pact and artifact-pin dependents.
//  7. With purge, the slug of the repository's project must be known.
//
// Execution:
//  1. Optional artifact purge via qits-artifacts.
//  2. GitHub backup twin rename (when BackupURL is a GitHub HTTPS URL).
//  3. Atomic catalog DB update (archived=true, archived_at, archived_<name>, backup_url, name index).
//  4. Wrapper .gitmodules + gitlink removal on archive/<oldName> and wrapper release request
//     (when declared). The branch is cut from the head of the archive/* branches the wrapper's
//     open release requests carry, else from main.
//  5. Publish RepositoryArchived + RepositoryRenamed (guaranteed once step 3 commits).
func (s *Service) Archive(ctx context.Context, row repositories.Repository, purge bool) (Answer, error) {
	if sameStr(row.Archetype, apigen.RepositoryArchetypeProject.String()) {
		return Answer{}, failure(http.StatusConflict, "wrapper-repository",
			"Cannot archive the project's wrapper repository ("+label(row)+"); archive individual component repositories instead.")
	}
	if sameStr(row.Archetype, apigen.RepositoryArchetypeAgentConfig.String()) {
		return Answer{}, failure(http.StatusConflict, "agent-config-repository",
			"Cannot archive the project's agent configuration repository ("+label(row)+").")
	}

	if row.Archived {
		if purge {
			return Answer{}, failure(http.StatusConflict, "already-archived",
				"Repository "+label(row)+" is already archived; cannot purge artifacts through archive on an already archived repository.")
		}
		return Answer{
			Outcome:      apigen.RepositoryArchiveOutcomeUnchanged,
			Archived:     true,
			PreviousName: row.Name,
			Name:         row.Name,
			Purged:       false,
			Detail:       "Repository " + label(row) + " is already archived; nothing changed.",
		}, nil
	}

	oldName := deref(row.Name)
	archivedName, err := names.ArchivedNameFor(oldName)
	if err != nil {
		return Answer{}, failure(http.StatusConflict, "invalid-name", err.Error())
	}

	// Collect ALL blockers across every pre-check before refusing.
	var blockers []string

	// Target name availability.
	ownerID, held, err := s.Names.Resolve(ctx, row.ProjectID, archivedName)
	if err != nil {
		return Answer{}, err
	}
	if held && ownerID != row.ID {
		blockers = append(blockers, fmt.Sprintf("target name '%s' is already taken by repository %s", archivedName, ownerID))
	}

	// Active deployments check (fail closed).
	if s.Deployments == nil {
		return Answer{}, failure(http.StatusServiceUnavailable, "deployments-check-unavailable",
			"No deployments active-check client is configured; cannot archive "+oldName+".")
	}
	depRes, err := s.Deployments.Check(ctx, deref(row.ProjectSlug), oldName)
	if err != nil {
		return Answer{}, upstreamFailure("deployments-check-failed", "Could not check active deployments for "+oldName, err)
	}
	if depRes.Active {
		for _, a := range depRes.Applications {
			entry := "active deployment: " + a.ApplicationName
			if a.EnvironmentName != "" {
				entry += " in " + a.EnvironmentName
			}
			if a.Status != "" {
				entry += " [" + a.Status + "]"
			}
			blockers = append(blockers, entry)
		}
		for _, r := range depRes.PendingRequests {
			name := r.ApplicationName
			if name == "" {
				name = r.ID
			}
			entry := "pending deployment request: " + name
			if r.EnvironmentName != "" {
				entry += " in " + r.EnvironmentName
			}
			if r.Status != "" {
				entry += " [" + r.Status + "]"
			}
			blockers = append(blockers, entry)
		}
		if len(depRes.Applications) == 0 && len(depRes.PendingRequests) == 0 {
			blockers = append(blockers, "active deployment reported by qits-deployments")
		}
	}

	// Open release requests check (fail closed).
	if s.Releases == nil {
		return Answer{}, failure(http.StatusServiceUnavailable, "release-requests-unavailable",
			"No qits-release client is configured; cannot archive "+oldName+".")
	}
	reqs, err := s.Releases.ListRequests(ctx, row.ID)
	if err != nil {
		return Answer{}, upstreamFailure("release-requests-failed", "Could not check release requests on qits-release for "+oldName, err)
	}
	seenRelease := map[string]bool{}
	for _, r := range reqs {
		state := strings.ToUpper(strings.TrimSpace(r.State))
		if !closedReleaseStates[state] {
			ref := strings.TrimSpace(r.QualifiedID)
			if ref == "" {
				ref = "one without a qualified id" // it blocks all the same
			}
			entry := fmt.Sprintf("open release request: %s (%s)", ref, state)
			if !seenRelease[entry] {
				seenRelease[entry] = true
				blockers = append(blockers, entry)
			}
		}
	}

	// Live dependents check (fail closed).
	if s.Blockers == nil {
		return Answer{}, failure(http.StatusServiceUnavailable, "archive-blockers-unavailable",
			"No qits-maintenance archive-blockers client is configured; cannot archive "+oldName+".")
	}
	depBlockers, err := s.Blockers.Check(ctx, oldName)
	if err != nil {
		return Answer{}, upstreamFailure("archive-blockers-failed", "Could not check live dependents for "+oldName, err)
	}
	if depBlockers.Blocked {
		for _, b := range depBlockers.Blockers {
			blockers = append(blockers, describeDependentBlocker(b))
		}
		if len(depBlockers.Blockers) == 0 {
			blockers = append(blockers, "live dependents reported by qits-maintenance")
		}
	}

	if len(blockers) > 0 {
		return Answer{}, failure(http.StatusConflict, "archive-blocked",
			"Cannot archive "+oldName+": "+strings.Join(blockers, "; "))
	}

	// A bare this host cannot read stops the archive before it changes
	// anything: the purge reads the repository, the last step the wrapper.
	application, project := oldName, ""
	if purge {
		// The purge removes only what this project published, named by its
		// slug: a project id would match nothing.
		if project = deref(row.ProjectSlug); strings.TrimSpace(project) == "" {
			return Answer{}, failure(http.StatusConflict, "project-slug-unknown",
				"No slug is known for project "+row.ProjectID+", so the artifacts of "+oldName+
					" cannot be purged. Nothing was archived or purged.")
		}
		if application, err = s.resolveApplicationName(ctx, row, oldName); err != nil {
			return Answer{}, err
		}
	}
	if _, _, err := s.wrapperBare(ctx, row); err != nil {
		return Answer{}, err
	}

	// --- Execution (all pre-checks passed) -----------------------------------

	// Step 1: Optional artifact purge.
	var removedPackages *int
	if purge {
		if s.Artifacts == nil {
			return Answer{}, failure(http.StatusServiceUnavailable, "artifacts-purge-unavailable",
				"No artifacts purge client is configured; cannot purge artifacts for "+oldName+".")
		}
		removed, err := s.Artifacts.Purge(ctx, application, project, oldName)
		if err != nil {
			return Answer{}, upstreamFailure("artifacts-purge-failed",
				fmt.Sprintf("Failed to purge published artifacts for application '%s' (%s)", application, oldName), err)
		}
		removedPackages = &removed
	}

	// Step 2: Backup twin rename (GitHub), before touching the database.
	newBackupURL := row.BackupURL
	if row.BackupURL != nil && strings.TrimSpace(*row.BackupURL) != "" {
		if s.BackupRenamer != nil {
			renamedURL, err := s.BackupRenamer.Rename(ctx, row.ProjectID, *row.BackupURL, archivedName)
			if err != nil {
				return Answer{}, upstreamFailure("backup-twin-rename-failed",
					fmt.Sprintf("Failed to rename backup twin for %s to %s", oldName, archivedName), err)
			}
			newBackupURL = &renamedURL
		} else if _, _, _, isGH := ParseGitHubHTTPS(*row.BackupURL); isGH {
			return Answer{}, failure(http.StatusServiceUnavailable, "backup-twin-rename-unavailable",
				"No GitHub backup twin renamer is configured; cannot archive "+oldName+".")
		}
	}

	// Step 3: Atomic catalog DB update (row + name index).
	archivedAt := s.now().UTC()
	err = s.Rows.Archive(ctx, row.ID, archivedName, newBackupURL, archivedAt)
	switch {
	case errors.Is(err, repositories.ErrNameTaken):
		return Answer{}, failure(http.StatusConflict, "name-taken",
			fmt.Sprintf("Cannot archive %s: target name '%s' is already taken by another repository.", oldName, archivedName))
	case errors.Is(err, repositories.ErrNotFound):
		return Answer{}, failure(http.StatusNotFound, "no-such-repository", "Repository not found: "+row.ID)
	case errors.Is(err, repositories.ErrNoProject):
		return Answer{}, failure(http.StatusNotFound, "no-such-project", "Project not found for repository "+row.ID)
	case err != nil:
		return Answer{}, err
	}

	// Step 4 & 5: Wrapper .gitmodules removal + announce events (events are
	// always published once Step 3 has committed).
	defer func() {
		s.announceArchived(ctx, row, oldName, archivedName, archivedAt)
		s.announceRenamed(ctx, row, oldName, archivedName, archivedAt)
	}()

	removal, err := s.removeFromWrapperOnBranch(ctx, row, oldName)
	if err != nil {
		return Answer{}, err
	}

	var detail strings.Builder
	detail.WriteString("Archived " + oldName + " as " + archivedName)
	if purge && removedPackages != nil {
		fmt.Fprintf(&detail, " (purged %d artifact package(s))", *removedPackages)
	}
	if removal != nil {
		detail.WriteString("; opened wrapper removal ")
		if removal.qualifiedID != "" {
			detail.WriteString(removal.qualifiedID + " on ")
		}
		detail.WriteString(removal.branch)
	}
	detail.WriteByte('.')

	s.log().Info("repository archived", "repository", row.ID, "previous", oldName, "name", archivedName, "purged", purge)
	ans := Answer{
		Outcome:         apigen.RepositoryArchiveOutcomeArchived,
		Archived:        true,
		PreviousName:    &oldName,
		Name:            &archivedName,
		Purged:          purge,
		RemovedPackages: removedPackages,
		Detail:          detail.String(),
	}
	if removal != nil {
		ans.Branch = strPtr(removal.branch)
		ans.Commit = strPtr(removal.commit)
		ans.QualifiedID = strPtr(removal.qualifiedID)
	}
	return ans, nil
}

// Unarchive restores an archived repository in the catalog and its original name.
// It does not modify the project wrapper and cannot restore purged artifacts.
func (s *Service) Unarchive(ctx context.Context, row repositories.Repository) (Answer, error) {
	if !row.Archived {
		return Answer{
			Outcome:      apigen.RepositoryArchiveOutcomeUnchanged,
			Archived:     false,
			PreviousName: row.Name,
			Name:         row.Name,
			Purged:       false,
			Detail:       "Repository " + label(row) + " is not archived; nothing changed.",
		}, nil
	}

	archivedName := deref(row.Name)
	restoredName, err := names.RestoredNameFrom(archivedName)
	if err != nil {
		return Answer{}, failure(http.StatusConflict, "invalid-name", err.Error())
	}
	if row.ProjectSlug != nil {
		if why := repositories.ReservedName(*row.ProjectSlug, restoredName); why != "" {
			return Answer{}, failure(http.StatusConflict, "reserved-name", why)
		}
	}

	ownerID, held, err := s.Names.Resolve(ctx, row.ProjectID, restoredName)
	if err != nil {
		return Answer{}, err
	}
	if held && ownerID != row.ID {
		return Answer{}, failure(http.StatusConflict, "name-taken",
			fmt.Sprintf("Cannot unarchive %s: original name '%s' is already taken by repository %s.", archivedName, restoredName, ownerID))
	}

	// Rename GitHub backup twin back before touching DB.
	restoredBackupURL := row.BackupURL
	if row.BackupURL != nil && strings.TrimSpace(*row.BackupURL) != "" {
		if s.BackupRenamer != nil {
			renamedURL, err := s.BackupRenamer.Rename(ctx, row.ProjectID, *row.BackupURL, restoredName)
			if err != nil {
				return Answer{}, upstreamFailure("backup-twin-rename-failed",
					fmt.Sprintf("Failed to rename backup twin for %s back to %s", archivedName, restoredName), err)
			}
			restoredBackupURL = &renamedURL
		} else if _, _, _, isGH := ParseGitHubHTTPS(*row.BackupURL); isGH {
			return Answer{}, failure(http.StatusServiceUnavailable, "backup-twin-rename-unavailable",
				"No GitHub backup twin renamer is configured; cannot unarchive "+archivedName+".")
		}
	}

	// Atomic catalog DB update.
	unarchivedAt := s.now().UTC()
	err = s.Rows.Unarchive(ctx, row.ID, restoredName, restoredBackupURL)
	switch {
	case errors.Is(err, repositories.ErrNameTaken):
		return Answer{}, failure(http.StatusConflict, "name-taken",
			fmt.Sprintf("Cannot unarchive %s: original name '%s' is already taken by another repository.", archivedName, restoredName))
	case errors.Is(err, repositories.ErrNotFound):
		return Answer{}, failure(http.StatusNotFound, "no-such-repository", "Repository not found: "+row.ID)
	case errors.Is(err, repositories.ErrNoProject):
		return Answer{}, failure(http.StatusNotFound, "no-such-project", "Project not found for repository "+row.ID)
	case err != nil:
		return Answer{}, err
	}

	s.announceUnarchived(ctx, row, archivedName, restoredName, unarchivedAt)
	s.announceRenamed(ctx, row, archivedName, restoredName, unarchivedAt)

	detail := "Unarchived " + archivedName + " as " + restoredName + " (wrapper was not modified)."
	s.log().Info("repository unarchived", "repository", row.ID, "previous", archivedName, "name", restoredName)
	return Answer{
		Outcome:      apigen.RepositoryArchiveOutcomeUnarchived,
		Archived:     false,
		PreviousName: &archivedName,
		Name:         &restoredName,
		Purged:       false,
		Detail:       detail,
	}, nil
}

// resolveApplicationName derives the application name for artifact purge from
// .config/qits/deployments.yml (application: or host: -> qits-<host>) or
// .config/qits/release.yml (contracts.application:) at main, falling back to oldName.
// Its error is a bare that cannot be opened.
func (s *Service) resolveApplicationName(ctx context.Context, row repositories.Repository, oldName string) (string, error) {
	if s.Repos == nil {
		return oldName, nil
	}
	repo, err := s.Repos.Open(row.ID)
	if err != nil {
		return "", err
	}
	if repo == nil {
		return oldName, nil
	}
	main := mainBranchOf(row)
	tip, err := repo.RefSHA(ctx, "refs/heads/"+main)
	if err != nil || tip == "" {
		return oldName, nil
	}
	if raw, ok, err := wrapper.ReadFile(ctx, repo, tip, deploymentsYML); err == nil && ok {
		var dep struct {
			Application string `yaml:"application"`
			Host        string `yaml:"host"`
		}
		if yaml.Unmarshal(raw, &dep) == nil {
			if app := strings.TrimSpace(dep.Application); app != "" {
				return app, nil
			}
			if host := strings.TrimSpace(dep.Host); host != "" {
				if strings.HasPrefix(host, "qits-") {
					return host, nil
				}
				return "qits-" + host, nil
			}
		}
	}
	if raw, ok, err := wrapper.ReadFile(ctx, repo, tip, releaseYML); err == nil && ok {
		var rel struct {
			Contracts struct {
				Application string `yaml:"application"`
			} `yaml:"contracts"`
		}
		if yaml.Unmarshal(raw, &rel) == nil {
			if app := strings.TrimSpace(rel.Contracts.Application); app != "" {
				return app, nil
			}
		}
	}
	return oldName, nil
}

// wrapperBare is the wrapper of row's project and its bare. Both are nil when
// the project has none on this host, or row is the wrapper.
func (s *Service) wrapperBare(ctx context.Context, row repositories.Repository) (*repositories.Repository, *gitrepo.Repo, error) {
	if s.Repos == nil {
		return nil, nil, nil
	}
	projectRows, err := s.Rows.ListProject(ctx, row.ProjectID)
	if err != nil {
		return nil, nil, err
	}
	wr := wrapper.WrapperOf(projectRows)
	if wr == nil || wr.ID == row.ID {
		return nil, nil, nil
	}
	repo, err := s.Repos.Open(wr.ID)
	if err != nil || repo == nil {
		return nil, nil, err
	}
	return wr, repo, nil
}

// removeFromWrapperOnBranch removes the submodule entry for oldName from the
// project wrapper's .gitmodules (and its gitlink) on branch archive/<oldName>
// and opens (or joins) a release request on qits-release. Returns nil when the
// project has no wrapper or the wrapper's main .gitmodules does not declare
// oldName.
//
// The branch is cut from the head of the archive/* branches the wrapper's open
// release requests already carry (see archiveBase), not from main: removals of
// adjacent .gitmodules sections on sibling branches conflict in qits-release's
// fold, stacked ones merge cleanly. The whole step runs under the wrapper's
// lock, so concurrent archives in one project stack rather than race.
func (s *Service) removeFromWrapperOnBranch(ctx context.Context, row repositories.Repository, oldName string) (*wrapperRemoval, error) {
	if s.Repos == nil || s.Writer == nil {
		return nil, nil
	}
	wr, wRepo, err := s.wrapperBare(ctx, row)
	if err != nil || wRepo == nil {
		return nil, err
	}
	defer s.lockWrapper(wr.ID)()

	wMain := mainBranchOf(*wr)
	onMain, wMainTip, err := wrapper.Gitmodules(ctx, wRepo, wMain)
	if err != nil {
		if errors.Is(err, wrapper.ErrMalformed) || errors.Is(err, wrapper.ErrNotAFile) || errors.Is(err, wrapper.ErrTooLarge) {
			return nil, failure(http.StatusUnprocessableEntity, "malformed-gitmodules",
				"The wrapper's .gitmodules cannot be read: "+err.Error())
		}
		return nil, err
	}
	if wMainTip == "" || onMain == "" {
		return nil, nil
	}
	entries, err := wrapper.Parse(onMain)
	if err != nil {
		return nil, failure(http.StatusUnprocessableEntity, "malformed-gitmodules",
			"The wrapper's .gitmodules cannot be read: "+err.Error())
	}
	if _, found := findWrapperEntry(entries, oldName); !found {
		return nil, nil
	}

	branch := archiveBranchPrefix + oldName
	ref := "refs/heads/" + branch
	wAddr := events.Address{RepoID: wr.ID, ProjectID: wr.ProjectID, RepoName: deref(wr.Name)}
	base, baseTip := s.archiveBase(ctx, wRepo, wr.ID, branch, wMain, wMainTip)
	tip, err := s.branchAt(ctx, wRepo, wAddr, ref, branch, base, baseTip)
	if err != nil {
		return nil, err
	}

	rawOnBranch, _, err := wrapper.ReadFile(ctx, wRepo, tip, wrapper.GitmodulesPath)
	if err != nil {
		return nil, err
	}
	onBranch := string(rawOnBranch)
	branchEntries, err := wrapper.Parse(onBranch)
	if err != nil {
		return nil, failure(http.StatusUnprocessableEntity, "malformed-gitmodules",
			"The wrapper's .gitmodules on "+branch+" cannot be read: "+err.Error())
	}
	commitSHA := tip
	if entry, found := findWrapperEntry(branchEntries, oldName); found {
		var removals []string
		if strings.TrimSpace(entry.Path) != "" {
			if !wrapper.SafePath(entry.Path) {
				return nil, failure(http.StatusUnprocessableEntity, "malformed-gitmodules",
					"The wrapper entry's path '"+entry.Path+"' is not a path this host writes.")
			}
			removals = []string{entry.Path}
		}
		entryName := entry.Name
		sha, _, err := s.Writer.Commit(ctx, wRepo, wAddr, branch, wrapper.Change{
			Amend:    func(content string) (string, error) { return wrapper.Remove(content, entryName) },
			Removals: removals,
			Message:  "chore(platform): archive " + oldName,
		})
		if errors.Is(err, wrapper.ErrMoved) {
			return nil, failure(http.StatusConflict, "branch-moved",
				"Could not commit wrapper removal onto "+branch+": the branch moved meanwhile; ask again.")
		}
		if err != nil {
			return nil, err
		}
		commitSHA = sha
	}

	opened, err := s.Releases.OpenRequest(ctx, wr.ID, branch)
	if err != nil {
		return nil, upstreamFailure("release-request-failed",
			fmt.Sprintf("Removed %s on wrapper branch %s, but failed to open wrapper release request", oldName, branch), err)
	}
	return &wrapperRemoval{
		branch:      branch,
		commit:      commitSHA,
		qualifiedID: opened.QualifiedID,
	}, nil
}

// findWrapperEntry matches a .gitmodules entry declaring oldName by section
// name, path basename, or relative URL (../<oldName>.git or ../<oldName>).
func findWrapperEntry(entries []wrapper.Entry, oldName string) (wrapper.Entry, bool) {
	for _, e := range entries {
		if e.Name == oldName {
			return e, true
		}
		if e.Path != "" && wrapper.Base(e.Path) == oldName {
			return e, true
		}
		if rel := relativeRepoName(e.URL); rel != "" && rel == oldName {
			return e, true
		}
	}
	return wrapper.Entry{}, false
}

func relativeRepoName(rawURL string) string {
	u := strings.TrimSpace(rawURL)
	if u == "" || strings.Contains(u, "://") {
		return ""
	}
	u = strings.TrimSuffix(u, "/")
	base := wrapper.Base(u)
	return strings.TrimSuffix(base, ".git")
}

// archiveBase is the branch and tip a new archive branch is cut from: the head
// of the chain of archive/* branches (other than branch) carried by the
// wrapper's open release requests whose tips main does not contain yet, or
// main itself when there are none. When the open archive branches do not form
// a chain, or qits-release cannot be asked, it logs and answers main: the
// archive itself has passed every check by now, and a branch cut from main is
// what it did before stacking existed — at worst a fold conflict a person
// resolves, not a failed archive.
func (s *Service) archiveBase(ctx context.Context, repo *gitrepo.Repo, wrapperID, branch, main, mainTip string) (string, string) {
	reqs, err := s.Releases.ListRequests(ctx, wrapperID)
	if err != nil {
		s.log().Warn("could not list the wrapper's release requests; cutting the archive branch from main",
			"wrapper", wrapperID, "branch", branch, "error", err)
		return main, mainTip
	}
	type candidate struct{ name, tip string }
	var open []candidate
	seen := map[string]bool{}
	for _, r := range reqs {
		if !openWrapperReleaseStates[strings.ToUpper(strings.TrimSpace(r.State))] {
			continue
		}
		for _, src := range r.Sources {
			name := strings.TrimSpace(src.Name)
			if !strings.EqualFold(strings.TrimSpace(src.Kind), "BRANCH") ||
				!strings.HasPrefix(name, archiveBranchPrefix) || name == branch || seen[name] {
				continue
			}
			seen[name] = true
			tip, err := repo.RefSHA(ctx, "refs/heads/"+name)
			if err != nil {
				s.log().Warn("could not read an open archive branch; ignoring it as a base",
					"wrapper", wrapperID, "branch", name, "error", err)
				continue
			}
			if tip == "" || ancestor(ctx, repo, tip, mainTip) {
				continue
			}
			open = append(open, candidate{name, tip})
		}
	}
	if len(open) == 0 {
		return main, mainTip
	}
	for _, head := range open {
		chained := true
		for _, other := range open {
			if !ancestor(ctx, repo, other.tip, head.tip) {
				chained = false
				break
			}
		}
		if chained {
			return head.name, head.tip
		}
	}
	names := make([]string, 0, len(open))
	for _, c := range open {
		names = append(names, c.name)
	}
	s.log().Warn("open archive branches do not form a chain; cutting the archive branch from main",
		"wrapper", wrapperID, "branch", branch, "open", names)
	return main, mainTip
}

// branchAt ensures branch exists at or ahead of baseTip, the tip of branch
// base: created at baseTip when absent, kept when it already contains baseTip,
// fast-forwarded when baseTip is ahead of it. A diverged branch is refused with
// 409.
func (s *Service) branchAt(ctx context.Context, repo *gitrepo.Repo, addr events.Address, ref, branch, base, baseTip string) (string, error) {
	tip, err := repo.RefSHA(ctx, ref)
	if err != nil {
		return "", err
	}
	moved := failure(http.StatusConflict, "branch-moved",
		"Could not create or update "+branch+": the branch moved meanwhile; ask again.")
	if tip == "" {
		if err := s.Writer.MoveRef(ctx, repo, addr, ref, "", baseTip, "chore(platform): start "+branch); err != nil {
			if errors.Is(err, wrapper.ErrMoved) {
				return "", moved
			}
			return "", err
		}
		return baseTip, nil
	}
	if ancestor(ctx, repo, baseTip, tip) {
		return tip, nil
	}
	if ancestor(ctx, repo, tip, baseTip) {
		if err := s.Writer.MoveRef(ctx, repo, addr, ref, tip, baseTip, "chore(platform): bring "+branch+" up to date with "+base); err != nil {
			if errors.Is(err, wrapper.ErrMoved) {
				return "", moved
			}
			return "", err
		}
		return baseTip, nil
	}
	return "", failure(http.StatusConflict, "branch-diverged",
		fmt.Sprintf("%s exists and has diverged from %s; delete the branch or bring it up to date with %s, and ask again.", branch, base, base))
}

func ancestor(ctx context.Context, repo *gitrepo.Repo, a, b string) bool {
	_, err := repo.Run(ctx, nil, "merge-base", "--is-ancestor", a, b)
	return err == nil
}

func (s *Service) announceArchived(ctx context.Context, row repositories.Repository, oldName, newName string, at time.Time) {
	s.publish(ctx, row, ArchivedEvent, at, archivedPayload{
		ProjectID:    projectRef(row),
		RepositoryID: row.ID,
		OldName:      oldName,
		NewName:      newName,
		ArchivedAt:   events.JavaInstant(at),
	})
}

func (s *Service) announceUnarchived(ctx context.Context, row repositories.Repository, oldName, newName string, at time.Time) {
	s.publish(ctx, row, UnarchivedEvent, at, unarchivedPayload{
		ProjectID:    projectRef(row),
		RepositoryID: row.ID,
		OldName:      oldName,
		NewName:      newName,
		UnarchivedAt: events.JavaInstant(at),
	})
}

func (s *Service) announceRenamed(ctx context.Context, row repositories.Repository, oldName, newName string, at time.Time) {
	s.publish(ctx, row, RenamedEvent, at, renamedPayload{
		ProjectID:    projectRef(row),
		RepositoryID: row.ID,
		OldName:      &oldName,
		NewName:      newName,
		RenamedAt:    events.JavaInstant(at),
	})
}

func (s *Service) publish(ctx context.Context, row repositories.Repository, name string, at time.Time, payload any) {
	if s.Announcer == nil || s.Announcer.Bus == nil {
		return
	}
	e := eventstream.Event{Name: name, OccurredAt: at, Payload: payload}
	if _, err := s.Announcer.Bus.Publish(ctx, e); err != nil {
		s.log().Error("could not publish", "event", name, "repository", row.ID, "error", err)
	}
}

func describeDependentBlocker(b DependentBlocker) string {
	hasPact := b.Pacts
	hasPins := len(b.Pins) > 0
	switch {
	case hasPact && hasPins:
		return "dependent repository " + b.Repository + " declares a pact and pins " + strings.Join(b.Pins, ", ")
	case hasPact:
		return "dependent repository " + b.Repository + " declares a pact"
	case hasPins:
		return "dependent repository " + b.Repository + " pins " + strings.Join(b.Pins, ", ")
	default:
		return "dependent repository " + b.Repository
	}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

func projectRef(row repositories.Repository) string {
	if row.ProjectSlug != nil && *row.ProjectSlug != "" {
		return *row.ProjectSlug
	}
	return row.ProjectID
}

func label(row repositories.Repository) string {
	if row.Name != nil && *row.Name != "" {
		return *row.Name
	}
	return row.ID
}

func mainBranchOf(row repositories.Repository) string {
	if row.MainBranch != nil && strings.TrimSpace(*row.MainBranch) != "" {
		return strings.TrimSpace(*row.MainBranch)
	}
	return defaultMainBranch
}

func sameStr(p *string, want string) bool { return p != nil && *p == want }

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
