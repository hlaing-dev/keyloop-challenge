package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/hlaing-dev/keyloop-challenge/internal/domain"
)

// Test-only access. This file is compiled only for tests, so none of it is
// part of the production API.

// MigrationLockID is the advisory lock Migrate holds.
const MigrationLockID = migrationLockID

// InsertAppointment stores a fully specified appointment under the dealership
// lock, without choosing resources, to set up fixtures and to exercise the
// constraints directly.
func (s *Store) InsertAppointment(ctx context.Context, a domain.Appointment) error {
	return mapWriteError(pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, lockDealership, a.DealershipID); err != nil {
			return err
		}
		return insert(ctx, tx, a)
	}))
}
