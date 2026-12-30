package maintenance

import (
	"context"

	"qits.wohlben.eu/qits-integrations-golib/db"
)

// RepackLockKey is the Postgres advisory lock key shared by every process of
// qits-githost-goservice so only one repack (or repack-pause lease) runs at a
// time across a start-first deploy's processes.
const RepackLockKey = "qits-githost-goservice:repack"

// PostgresLock returns a non-blocking session-level Postgres advisory lock
// keyed by key. The returned unlock function releases both the advisory lock
// and the pooled connection.
func PostgresLock(pool *db.Pool, key string) func(context.Context) (func(), bool, error) {
	if key == "" {
		key = RepackLockKey
	}
	return func(ctx context.Context) (func(), bool, error) {
		conn, err := pool.Acquire(ctx)
		if err != nil {
			return nil, false, err
		}
		var ok bool
		if err := conn.QueryRow(ctx, "select pg_try_advisory_lock(hashtext($1))", key).Scan(&ok); err != nil || !ok {
			conn.Release()
			return nil, false, err
		}
		return func() {
			_, _ = conn.Exec(context.Background(), "select pg_advisory_unlock(hashtext($1))", key)
			conn.Release()
		}, true, nil
	}
}
