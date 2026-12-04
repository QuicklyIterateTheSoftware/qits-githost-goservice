package loc

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/store"
)

// KeptPerRepository is how many counts one repository keeps. Past it the
// oldest go; losing one costs a rescan.
const KeptPerRepository = 20

// Store keeps the counts in repository_loc. The single reads and the write
// are fail-soft: the scanner can always answer instead, so a database that
// cannot answer costs a rescan and a warning, never an error. The bulk
// reads are strict, because the list API has no scanner to fall back on.
type Store struct {
	// Deps gives the database and the log, read on every call.
	Deps *app.Deps
}

func (s *Store) queries() *store.Queries { return store.New(s.Deps.DB) }

func (s *Store) log() *slog.Logger { return s.Deps.Log }

// Key names one count.
type Key struct{ RepositoryID, CommitSHA string }

// Stored is a stored count and the commit it counts.
type Stored struct{ CommitSHA, Payload string }

// Find returns the stored payload of one commit. ok is false when there is
// none and when the database cannot answer.
func (s *Store) Find(ctx context.Context, repoID, sha string) (payload string, ok bool) {
	payload, err := s.queries().FindLoc(ctx, store.FindLocParams{RepositoryID: repoID, CommitSha: sha})
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			s.log().Warn("could not read a stored line count; counting again", "repository", repoID, "commit", sha, "error", err)
		}
		return "", false
	}
	return payload, true
}

// FindAll returns the stored payload of each key that has one.
func (s *Store) FindAll(ctx context.Context, keys []Key) (map[Key]string, error) {
	out := map[Key]string{}
	if len(keys) == 0 {
		return out, nil
	}
	wanted := map[Key]bool{}
	var ids, shas []string
	for _, k := range keys {
		wanted[k] = true
		ids = append(ids, k.RepositoryID)
		shas = append(shas, k.CommitSHA)
	}
	rows, err := s.queries().FindLocs(ctx, store.FindLocsParams{RepositoryIds: ids, CommitShas: shas})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		k := Key{r.RepositoryID, r.CommitSha}
		if wanted[k] {
			out[k] = r.Payload
		}
	}
	return out, nil
}

// Newest returns the newest stored count of each repository that has one.
func (s *Store) Newest(ctx context.Context, repoIDs []string) (map[string]Stored, error) {
	out := map[string]Stored{}
	if len(repoIDs) == 0 {
		return out, nil
	}
	rows, err := s.queries().NewestLocs(ctx, repoIDs)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.RepositoryID] = Stored{r.CommitSha, r.Payload}
	}
	return out, nil
}

// SaveQuietly stores one count unless one is there already, and prunes the
// repository to KeptPerRepository. A failure is logged, not returned.
func (s *Store) SaveQuietly(ctx context.Context, repoID, sha, payload string) {
	if err := s.save(ctx, repoID, sha, payload); err != nil {
		s.log().Warn("could not store a line count; it will be counted again", "repository", repoID, "commit", sha, "error", err)
	}
}

func (s *Store) save(ctx context.Context, repoID, sha, payload string) error {
	tx, err := s.Deps.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	q := store.New(tx)
	n, err := q.InsertLoc(ctx, store.InsertLocParams{RepositoryID: repoID, CommitSha: sha, Payload: payload})
	if err != nil {
		return err
	}
	if n == 0 {
		return nil // another writer got here first; the payload is the same
	}
	if err := q.PruneLoc(ctx, store.PruneLocParams{RepositoryID: repoID, Kept: KeptPerRepository}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
