package backup

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/forge"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/store"
)

// Refusal is an answer a person gets instead of the result: an HTTP status,
// the code the APIs put in `error`, and a sentence.
type Refusal struct {
	Status int
	Code   string
	Detail string
}

func (r *Refusal) Error() string { return r.Detail }

func refuse(status int, code, detail string) error { return &Refusal{status, code, detail} }

// Reset is one reset of a backup twin (qits-projects'
// RepositoryBackupResetDto).
type Reset struct {
	RepositoryID  string
	Kind          string
	TwinShaBefore *string
	PushedSha     string
	DecidedBy     string
	DecidedAt     string
	Reason        string
	// Repository is the repository's name; null when it has none.
	Repository *string
}

// recordTimeout bounds recording a reset. It outlasts the patience of the
// database pool (db.Patience, 14 s).
const recordTimeout = 20 * time.Second

// ResetTwin pushes this host's main onto the twin whose main the backup
// cannot push to (qits-projects' RepositoryService.resetBackupTwin,
// qits-1885), under the repository's backup lock. A twin with no main, at
// ours or behind ours is fast-forwarded with the backup's own push
// (FAST_FORWARD). A twin whose main shares no commit with ours has main
// force-updated under a lease on the sha read, tags without force
// (UNRELATED_RESET); only main is ever forced. A twin ahead of ours or
// diverged from a common base is refused (409), and nothing is pushed. The
// push is atomic. actor is who decided.
func (s *Service) ResetTwin(ctx context.Context, id, reason, actor string) (Reset, error) {
	var out Reset
	var err error
	s.Exclusively(id, func() { out, err = s.resetTwin(ctx, id, reason, actor) })
	return out, err
}

func (s *Service) resetTwin(ctx context.Context, id, reason, actor string) (Reset, error) {
	t, err := s.target(ctx, id)
	switch {
	case t.row.ID == "" && errors.Is(err, errNothing):
		return Reset{}, refuse(http.StatusNotFound, "no-such-repository", "")
	case t.row.ID == "":
		return Reset{}, err
	case strings.TrimSpace(reason) == "":
		return Reset{}, refuse(http.StatusBadRequest, "bad-request", "A reason is required: say why the twin's main may be replaced.")
	case errors.Is(err, errNothing):
		return Reset{}, refuse(http.StatusConflict, "no-backup-twin", "The repository has no backup twin; there is nothing to reset.")
	case errors.Is(err, gitrepo.ErrUnreadable):
		return Reset{}, err
	case err != nil:
		return Reset{}, refuse(http.StatusConflict, "no-backup-target", err.Error())
	}
	mainRef := "refs/heads/" + t.branch
	ours, err := t.repo.RefSHA(ctx, mainRef)
	if err != nil {
		return Reset{}, err
	}
	if ours == "" {
		return Reset{}, refuse(http.StatusConflict, "no-main", "The git host holds no "+t.branch+"; there is nothing to back up.")
	}
	refs, err := s.Git.LsRemoteForProject(ctx, t.row.ProjectID, t.repo.Dir, t.url, mainRef)
	if err != nil {
		return Reset{}, refuse(http.StatusBadGateway, "twin-unreadable", "The twin could not be read: "+forge.ShortDetail(err.Error()))
	}
	twin := refs[mainRef]
	kind := apigen.RepositoryBackupResetKindFastForward
	if twin != "" && twin != ours {
		if kind, err = s.classify(ctx, t, ours, twin); err != nil {
			return Reset{}, err
		}
	}
	before := []string{"push", "--atomic"}
	if kind == apigen.RepositoryBackupResetKindUnrelatedReset {
		before = append(before, "--force-with-lease="+mainRef+":"+twin)
	}
	before = append(before, "--end-of-options")
	if _, err := s.Git.RunRemote(ctx, t.row.ProjectID, t.repo.Dir, t.url, before, ours+":"+mainRef, "refs/tags/*:refs/tags/*"); err != nil {
		text := err.Error()
		if strings.Contains(text, "stale info") || strings.Contains(text, "non-fast-forward") || strings.Contains(text, "fetch first") {
			return Reset{}, refuse(http.StatusConflict, "twin-moved", "The twin moved since it was read at "+orNone(twin)+
				"; nothing was pushed. Ask again to read it afresh.")
		}
		return Reset{}, refuse(http.StatusBadGateway, "push-failed", "The push to the twin failed: "+forge.ShortDetail(text))
	}
	// The twin has moved: that is recorded also when the caller has left.
	ctx, done := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer done()
	s.succeeded(ctx, id, ours)
	at := time.Now().UTC()
	r := Reset{RepositoryID: id, Kind: kind.String(), PushedSha: ours, DecidedBy: actor, DecidedAt: events.JavaInstant(at),
		Reason: strings.TrimSpace(reason)}
	p := store.InsertBackupResetParams{ID: repositories.NewID(), RepositoryID: id, Kind: kind.String(), PushedSha: ours,
		DecidedBy: actor, DecidedAt: pgtype.Timestamptz{Time: at, Valid: true}, Reason: r.Reason}
	if twin != "" {
		r.TwinShaBefore = &twin
		p.TwinShaBefore = pgtype.Text{String: twin, Valid: true}
	}
	if err := store.New(s.Rows.DB).InsertBackupReset(ctx, p); err != nil {
		// The twin has moved already: the reset stands, only its record is lost.
		s.Log.Error("the backup reset could not be recorded", "repository", id, "error", err)
	}
	s.Log.Info("backup twin reset", "repository", id, "kind", kind.String(), "by", actor, "from", orNone(twin), "to", ours, "reason", r.Reason)
	return r, nil
}

// The refusals of CheckCopy.
const (
	CopyNeedsSignIn = "backup-sign-in-needed"
	CopyUnreachable = "backup-copy-unreachable"
	CopyNotEmpty    = "backup-copy-not-empty"
	CopyUnrelated   = "backup-copy-unrelated"
	CopyNotWritable = "backup-copy-not-writable"
)

// copyCheckTimeout bounds the first question to a forge that may not answer.
const copyCheckTimeout = 30 * time.Second

// CheckCopy answers nil when id may be backed up to copyURL, which is not
// stored yet: the forge answers, the copy is empty or its main is ours or
// behind it, and the forge takes a push there with the sign-in the backups
// have. That last question is a push that sends nothing (--dry-run), because a
// public repository answers every reader. Else a *Refusal says why.
func (s *Service) CheckCopy(ctx context.Context, id, copyURL string) error {
	row, err := s.Rows.Get(ctx, id)
	if err != nil {
		return err
	}
	t := target{row: row, url: copyURL}
	if s.Git.Check(copyURL) != nil {
		return refuse(http.StatusBadRequest, "backup-url-refused", "The url is not one this host pushes to.")
	}
	if t.repo, err = s.Repos.Open(id); err != nil {
		return err
	}
	if t.repo == nil {
		return refuse(http.StatusConflict, "no-main", "The git host holds nothing of the repository; there is nothing to back up.")
	}
	if t.branch, err = mainBranch(ctx, t.repo, row); err != nil {
		return err
	}
	mainRef := "refs/heads/" + t.branch
	ours, err := t.repo.RefSHA(ctx, mainRef)
	if err != nil {
		return err
	}
	if ours == "" {
		return refuse(http.StatusConflict, "no-main", "The git host holds no "+t.branch+" of the repository; there is nothing to back up.")
	}
	quick := *s.Git
	quick.Timeout = copyCheckTimeout
	refs, err := quick.LsRemoteForProject(ctx, row.ProjectID, t.repo.Dir, copyURL)
	if err != nil {
		return copyRefused(copyURL, CopyUnreachable, "could not be read", err)
	}
	twin := refs[mainRef]
	delete(refs, "HEAD")
	switch {
	case twin == "" && len(refs) > 0:
		return refuse(http.StatusConflict, CopyNotEmpty, copyURL+" is not empty and has no "+t.branch+
			", so it is not a copy of this repository. Take an empty one.")
	case twin != "" && twin != ours:
		kind, err := s.classify(ctx, t, ours, twin)
		if err != nil {
			return err
		}
		if kind == apigen.RepositoryBackupResetKindUnrelatedReset {
			return refuse(http.StatusConflict, CopyUnrelated, copyURL+" has a "+t.branch+
				" that shares no history with ours, so it is another repository or was created with a first commit. Take an empty one.")
		}
	}
	if _, err := quick.RunRemote(ctx, row.ProjectID, t.repo.Dir, copyURL, []string{"push", "--dry-run", "--end-of-options"}, ours+":"+mainRef); err != nil {
		return copyRefused(copyURL, CopyNotWritable, "takes no push", err)
	}
	return nil
}

// copyRefused is the refusal of a copy whose forge answered with err.
func copyRefused(copyURL, code, what string, err error) error {
	why := err.Error()
	var f *forge.Failure
	if errors.As(err, &f) {
		why = forge.FirstErrorLine(f)
	}
	if forge.IsAuthFailure(err.Error()) {
		return refuse(http.StatusConflict, CopyNeedsSignIn, "The forge refuses "+copyURL+" to the sign-in the backups have here, or the repository does not exist. git: "+why)
	}
	return refuse(http.StatusConflict, code, copyURL+" "+what+". git: "+why)
}

func orNone(sha string) string {
	if sha == "" {
		return "(no main)"
	}
	return sha
}

// classify says where the twin's main stands against ours, both known and
// different: the twin's commits are fetched into a scratch repository that
// borrows this host's objects, so the bare itself gets nothing.
func (s *Service) classify(ctx context.Context, t target, ours, twin string) (none apigen.RepositoryBackupResetKind, _ error) {
	sc, err := s.scratch(ctx, t)
	if err != nil {
		return none, err
	}
	defer sc.discard()
	if _, err := s.Git.RunRemote(ctx, t.row.ProjectID, sc.dir, t.url, []string{"fetch", "--no-tags", "--no-write-fetch-head", "--end-of-options"},
		"+refs/heads/"+t.branch+":refs/qits-probe/twin"); err != nil {
		return none, refuse(http.StatusBadGateway, "twin-unreadable", "The twin could not be fetched: "+forge.ShortDetail(err.Error()))
	}
	if code, _, err := sc.git(ctx, "merge-base", "--is-ancestor", twin, ours); err != nil {
		return none, err
	} else if code == 0 {
		return apigen.RepositoryBackupResetKindFastForward, nil
	}
	if code, _, err := sc.git(ctx, "merge-base", "--is-ancestor", ours, twin); err != nil {
		return none, err
	} else if code == 0 {
		return none, refuse(http.StatusConflict, "twin-ahead", "The twin is ahead: its "+t.branch+" at "+twin+" contains ours at "+ours+
			". Nothing was pushed; the twin holds commits the platform does not have.")
	}
	code, base, err := sc.git(ctx, "merge-base", ours, twin)
	switch {
	case err != nil:
		return none, err
	case code == 0:
		return none, refuse(http.StatusConflict, "twin-diverged", "The twin has diverged: its "+t.branch+" at "+twin+" and ours at "+ours+
			" share "+strings.TrimSpace(base)+". Nothing was pushed; only unrelated history is reset.")
	}
	return apigen.RepositoryBackupResetKindUnrelatedReset, nil
}

// scratchRepo is an empty bare repository that reads the bare's objects
// through alternates, for what a twin sends.
type scratchRepo struct {
	dir string
	bin string
}

func (s *Service) scratch(ctx context.Context, t target) (*scratchRepo, error) {
	dir, err := os.MkdirTemp("", "qits-backup-probe-")
	if err != nil {
		return nil, err
	}
	sc := &scratchRepo{dir: dir, bin: s.Git.Bin}
	if code, out, err := sc.git(ctx, "init", "--bare", "--quiet", dir); err != nil || code != 0 {
		sc.discard()
		return nil, errors.Join(err, errors.New("git init: "+out))
	}
	objects, err := filepath.Abs(filepath.Join(t.repo.Dir, "objects"))
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, "objects", "info", "alternates"), []byte(objects+"\n"), 0o600)
	}
	if err != nil {
		sc.discard()
		return nil, err
	}
	return sc, nil
}

func (sc *scratchRepo) discard() { _ = os.RemoveAll(sc.dir) }

// git runs a local git verb in the scratch repository. It answers the exit
// code; err is only a git that could not run, or an exit above 1.
func (sc *scratchRepo) git(ctx context.Context, args ...string) (int, string, error) {
	cmd := exec.CommandContext(ctx, sc.bin, args...)
	cmd.Dir = sc.dir
	cmd.Env = append(gitrepo.BaseEnv(), "GIT_DIR="+sc.dir)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, out.String(), nil
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		return 1, out.String(), nil
	case errors.As(err, &exit):
		return exit.ExitCode(), out.String(), errors.New("git " + args[0] + " failed [" + strconv.Itoa(exit.ExitCode()) + "]: " + strings.TrimSpace(out.String()))
	}
	return -1, out.String(), err
}

// Resets are id's backup resets, newest first.
func (s *Service) Resets(ctx context.Context, id string) ([]Reset, error) {
	if _, err := s.Rows.Get(ctx, id); err != nil {
		return nil, err
	}
	list, err := store.New(s.Rows.DB).ListBackupResets(ctx, id)
	if err != nil {
		return nil, err
	}
	out := make([]Reset, 0, len(list))
	for _, r := range list {
		x := Reset{RepositoryID: r.RepositoryID, Kind: r.Kind, PushedSha: r.PushedSha, DecidedBy: r.DecidedBy,
			DecidedAt: events.JavaInstant(r.DecidedAt.Time), Reason: r.Reason}
		if r.TwinShaBefore.Valid {
			x.TwinShaBefore = &r.TwinShaBefore.String
		}
		out = append(out, x)
	}
	return out, nil
}

// Status is how main stands against the twin (qits-projects'
// SyncStatusDto). Ahead and Behind are null when they could not be counted.
type Status struct {
	Branch          string
	RemoteReachable bool
	RemoteExists    bool
	Ahead           *int
	Behind          *int
}

// SyncStatus says how far this host's main is ahead of and behind the
// twin's (qits-projects' RepositoryService.syncStatus). An unreachable twin
// is remoteReachable false; no twin, or no main on either side, is
// remoteExists false.
func (s *Service) SyncStatus(ctx context.Context, id string) (Status, error) {
	t, err := s.target(ctx, id)
	switch {
	case t.row.ID == "" && errors.Is(err, errNothing):
		return Status{}, repositories.ErrNotFound
	case t.row.ID == "", errors.Is(err, gitrepo.ErrUnreadable):
		return Status{}, err
	}
	st := Status{Branch: t.branch, RemoteReachable: true}
	if t.repo == nil {
		repo, oerr := s.Repos.Open(id)
		if oerr != nil {
			return Status{}, oerr
		}
		t.repo = repo
	}
	if t.repo != nil && st.Branch == "" {
		st.Branch, _ = mainBranch(ctx, t.repo, t.row)
	}
	if errors.Is(err, errNothing) || t.repo == nil || st.Branch == "" {
		return st, nil
	}
	if err != nil {
		st.RemoteReachable = false
		return st, nil
	}
	mainRef := "refs/heads/" + t.branch
	local, err := t.repo.RefSHA(ctx, mainRef)
	if err != nil {
		return Status{}, err
	}
	if local == "" {
		return st, nil
	}
	refs, err := s.Git.LsRemoteForProject(ctx, t.row.ProjectID, t.repo.Dir, t.url, mainRef)
	if err != nil {
		st.RemoteReachable = false
		return st, nil
	}
	remote := refs[mainRef]
	if remote == "" {
		return st, nil
	}
	st.RemoteExists = true
	if remote == local {
		zero := 0
		st.Ahead, st.Behind = &zero, &zero
		return st, nil
	}
	st.Ahead, st.Behind = s.count(ctx, t, remote, local)
	return st, nil
}

// count is how many commits local has that remote has not, and the other
// way round; nil when they could not be counted.
func (s *Service) count(ctx context.Context, t target, remote, local string) (ahead, behind *int) {
	sc, err := s.scratch(ctx, t)
	if err != nil {
		return nil, nil
	}
	defer sc.discard()
	if _, err := s.Git.RunRemote(ctx, t.row.ProjectID, sc.dir, t.url, []string{"fetch", "--no-tags", "--no-write-fetch-head", "--end-of-options"},
		"+refs/heads/"+t.branch+":refs/qits-probe/twin"); err != nil {
		return nil, nil
	}
	code, out, err := sc.git(ctx, "rev-list", "--left-right", "--count", remote+"..."+local)
	fields := strings.Fields(out)
	if err != nil || code != 0 || len(fields) != 2 {
		return nil, nil
	}
	b, err1 := strconv.Atoi(fields[0])
	a, err2 := strconv.Atoi(fields[1])
	if err1 != nil || err2 != nil {
		return nil, nil
	}
	return &a, &b
}
