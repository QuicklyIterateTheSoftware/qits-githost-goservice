package repositories

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-githost-goservice/internal/store"
)

// Decision is who decided something, when and why.
type Decision struct {
	By     string
	At     time.Time
	Reason string
}

// AddressChange is a repository whose backup address a decision changed
// (qits-5776).
type AddressChange struct {
	RepositoryID string
	// Name is the repository's name; nil when it has none, or is gone.
	Name *string
	// BackupURL is the new address, nil for none; Previous the one before.
	BackupURL *string
	Previous  *string
	Decision
}

// ErrAddressMoved is a wrapper whose backup address is not the one the caller
// read.
var ErrAddressMoved = errors.New("repositories: the backup address changed meanwhile")

// SetWrapperAddress makes backupURL the backup address of the wrapper, the
// repository wrapperID of the project, and records the decision. previous is
// the address the caller read: another one now is ErrAddressMoved.
func (x *Rows) SetWrapperAddress(ctx context.Context, projectID, wrapperID, backupURL string, previous *string, d Decision) error {
	return x.inProject(ctx, projectID, func(q *store.Queries) error {
		r, err := q.GetRepository(ctx, wrapperID)
		if err != nil {
			return err
		}
		if held := text(r.BackupUrl); (held == nil) != (previous == nil) || held != nil && *held != *previous {
			return ErrAddressMoved
		}
		return changeAddress(ctx, q, projectID, AddressChange{RepositoryID: wrapperID, BackupURL: &backupURL, Previous: previous, Decision: d})
	})
}

// RemoveAddresses takes the backup address of every repository of the project
// that has one, archived ones too, and records the decision for each.
func (x *Rows) RemoveAddresses(ctx context.Context, projectID string, d Decision) ([]AddressChange, error) {
	var out []AddressChange
	err := x.inProject(ctx, projectID, func(q *store.Queries) error {
		out = nil
		rows, err := q.ListProjectRepositories(ctx, projectID)
		if err != nil {
			return err
		}
		for _, r := range rows {
			previous := text(r.BackupUrl)
			if previous == nil {
				continue
			}
			c := AddressChange{RepositoryID: r.ID, Name: text(r.Name), Previous: previous, Decision: d}
			if err := changeAddress(ctx, q, projectID, c); err != nil {
				return err
			}
			out = append(out, c)
		}
		return nil
	})
	return out, err
}

func changeAddress(ctx context.Context, q *store.Queries, projectID string, c AddressChange) error {
	if _, err := q.SetBackupAddress(ctx, store.SetBackupAddressParams{ID: c.RepositoryID, BackupUrl: pgText(c.BackupURL)}); err != nil {
		return err
	}
	return q.InsertBackupAddress(ctx, store.InsertBackupAddressParams{ID: NewID(), ProjectID: projectID, RepositoryID: c.RepositoryID,
		BackupUrl: pgText(c.BackupURL), PreviousBackupUrl: pgText(c.Previous), DecidedBy: c.By,
		DecidedAt: pgtype.Timestamptz{Time: c.At, Valid: true}, Reason: c.Reason})
}

// AddressChanges are the decisions about the project's backup addresses,
// newest first.
func (x *Rows) AddressChanges(ctx context.Context, projectID string) ([]AddressChange, error) {
	list, err := store.New(x.DB).ListBackupAddresses(ctx, projectID)
	if err != nil {
		return nil, err
	}
	out := make([]AddressChange, 0, len(list))
	for _, r := range list {
		out = append(out, AddressChange{RepositoryID: r.RepositoryID, Name: text(r.Name), BackupURL: text(r.BackupUrl),
			Previous: text(r.PreviousBackupUrl), Decision: Decision{By: r.DecidedBy, At: r.DecidedAt.Time, Reason: r.Reason}})
	}
	return out, nil
}
