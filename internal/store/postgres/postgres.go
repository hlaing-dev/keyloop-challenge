// Package postgres is the production booking.Store, backed by PostgreSQL.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hlaing-dev/keyloop-challenge/internal/domain"
	"github.com/hlaing-dev/keyloop-challenge/migrations"
)

const (
	sqlStateExclusionViolation = "23P01"
	sqlStateUniqueViolation    = "23505"
	sqlStateDeadlock           = "40P01"
	sqlStateLockNotAvailable   = "55P03" // lock_timeout expired
	idempotencyConstraint      = "appointment_idempotency_key_key"
	vehicleOverlapConstraint   = "no_vehicle_overlap"
	migrationLockID            = 7_240_001 // arbitrary, app-wide advisory lock key
)

// Server-side limits, so one stuck writer cannot block a dealership: a booking
// waits at most LockTimeout for the per-dealership advisory lock, and no
// statement runs longer than StatementTimeout.
const (
	LockTimeout      = 2 * time.Second
	StatementTimeout = 5 * time.Second
)

// Configure applies the timeouts to every connection the pool opens.
func Configure(cfg *pgxpool.Config) {
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = strconv.FormatInt(LockTimeout.Milliseconds(), 10)
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = strconv.FormatInt(StatementTimeout.Milliseconds(), 10)
}

// Store implements booking.Store.
type Store struct {
	pool *pgxpool.Pool
}

// New wraps a pool.
func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Ping checks connectivity (readiness probe).
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// Migrate applies embedded migrations once each. An advisory lock makes it
// safe when several replicas start at the same time.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrationLockID); err != nil {
		return err
	}
	defer conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, migrationLockID) //nolint:errcheck

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return err
	}
	names, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	for _, name := range names {
		var applied bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, name).Scan(&applied); err != nil {
			return err
		}
		if applied {
			continue
		}
		body, err := migrations.FS.ReadFile(name)
		if err != nil {
			return err
		}
		err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, string(body)); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, name)
			return err
		})
		if err != nil {
			return fmt.Errorf("migration %s: %w", name, err)
		}
	}
	return nil
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrNotFound
	}
	return err
}

// GetDealership implements booking.Store.
func (s *Store) GetDealership(ctx context.Context, id uuid.UUID) (domain.Dealership, error) {
	var (
		d             domain.Dealership
		tz            string
		opens, closes int
	)
	err := s.pool.QueryRow(ctx, `
		SELECT id, name, timezone,
		       (EXTRACT(HOUR FROM opens_at) * 60 + EXTRACT(MINUTE FROM opens_at))::int,
		       (EXTRACT(HOUR FROM closes_at) * 60 + EXTRACT(MINUTE FROM closes_at))::int
		FROM dealership WHERE id = $1`, id).Scan(&d.ID, &d.Name, &tz, &opens, &closes)
	if err != nil {
		return d, notFound(err)
	}
	if d.Location, err = time.LoadLocation(tz); err != nil {
		return d, fmt.Errorf("dealership %s has invalid timezone %q: %w", id, tz, err)
	}
	d.Opens, d.Closes = domain.ClockTime(opens), domain.ClockTime(closes)
	return d, nil
}

// GetServiceType implements booking.Store.
func (s *Store) GetServiceType(ctx context.Context, id uuid.UUID) (domain.ServiceType, error) {
	var (
		st  domain.ServiceType
		min int
	)
	err := s.pool.QueryRow(ctx, `SELECT id, name, duration_minutes, required_skill FROM service_type WHERE id = $1`, id).
		Scan(&st.ID, &st.Name, &min, &st.RequiredSkill)
	st.Duration = time.Duration(min) * time.Minute
	return st, notFound(err)
}

// GetVehicle implements booking.Store.
func (s *Store) GetVehicle(ctx context.Context, id uuid.UUID) (domain.Vehicle, error) {
	var v domain.Vehicle
	err := s.pool.QueryRow(ctx, `SELECT id, customer_id, vin, make, model FROM vehicle WHERE id = $1`, id).
		Scan(&v.ID, &v.CustomerID, &v.VIN, &v.Make, &v.Model)
	return v, notFound(err)
}

// LoadCapacity implements booking.Store. The overlap filter (&&) is served by
// the GiST indexes that back the exclusion constraints.
func (s *Store) LoadCapacity(ctx context.Context, dealershipID uuid.UUID, w domain.Interval) (domain.Capacity, error) {
	var c domain.Capacity

	rows, err := s.pool.Query(ctx, `
		SELECT t.id, t.name, t.skills, lower(a.slot), upper(a.slot)
		FROM technician t
		LEFT JOIN appointment a
		  ON a.technician_id = t.id AND a.status = 'confirmed' AND a.slot && tstzrange($2, $3, '[)')
		WHERE t.dealership_id = $1
		ORDER BY t.name, t.id, lower(a.slot)`, dealershipID, w.Start, w.End)
	if err != nil {
		return c, err
	}
	for rows.Next() {
		var (
			id         uuid.UUID
			name       string
			skills     []string
			start, end *time.Time
		)
		if err := rows.Scan(&id, &name, &skills, &start, &end); err != nil {
			return c, err
		}
		if n := len(c.Technicians); n == 0 || c.Technicians[n-1].ID != id {
			c.Technicians = append(c.Technicians, domain.Technician{Resource: domain.Resource{ID: id, Name: name}, Skills: skills})
		}
		if start != nil {
			t := &c.Technicians[len(c.Technicians)-1]
			t.Busy = append(t.Busy, domain.Interval{Start: *start, End: *end})
		}
	}
	if err := rows.Err(); err != nil {
		return c, err
	}

	rows, err = s.pool.Query(ctx, `
		SELECT b.id, b.name, lower(a.slot), upper(a.slot)
		FROM service_bay b
		LEFT JOIN appointment a
		  ON a.bay_id = b.id AND a.status = 'confirmed' AND a.slot && tstzrange($2, $3, '[)')
		WHERE b.dealership_id = $1
		ORDER BY b.name, b.id, lower(a.slot)`, dealershipID, w.Start, w.End)
	if err != nil {
		return c, err
	}
	for rows.Next() {
		var (
			id         uuid.UUID
			name       string
			start, end *time.Time
		)
		if err := rows.Scan(&id, &name, &start, &end); err != nil {
			return c, err
		}
		if n := len(c.Bays); n == 0 || c.Bays[n-1].ID != id {
			c.Bays = append(c.Bays, domain.Resource{ID: id, Name: name})
		}
		if start != nil {
			b := &c.Bays[len(c.Bays)-1]
			b.Busy = append(b.Busy, domain.Interval{Start: *start, End: *end})
		}
	}
	return c, rows.Err()
}

// InsertAppointment implements booking.Store.
//
// The exclusion constraints are the guarantee against double booking. On
// their own, though, concurrent inserts that clash on BOTH constraints
// (same technician and same bay) wait on each other's uncommitted rows and
// Postgres aborts one with a deadlock (40P01). Our concurrency test found
// this. So inserts take a transaction-scoped advisory lock per dealership:
// writers for one dealership queue briefly, a loser sees the winner's
// committed row and gets a clean 23P01, and different dealerships never
// block each other. Reads (availability, capacity) stay lock-free.
func (s *Store) InsertAppointment(ctx context.Context, a domain.Appointment) error {
	var key *string
	if a.IdempotencyKey != "" {
		key = &a.IdempotencyKey
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0))`, a.DealershipID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO appointment (id, dealership_id, customer_id, vehicle_id, service_type_id,
			                         technician_id, bay_id, slot, status, idempotency_key, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, tstzrange($8, $9, '[)'), $10, $11, $12)`,
			a.ID, a.DealershipID, a.CustomerID, a.VehicleID, a.ServiceTypeID,
			a.TechnicianID, a.BayID, a.Slot.Start, a.Slot.End, a.Status, key, a.CreatedAt)
		return err
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case pgErr.Code == sqlStateLockNotAvailable:
			// Another writer held the dealership lock past LockTimeout. Waiting
			// longer or retrying here would pile up requests: let the client retry.
			return domain.ErrUnavailable
		case pgErr.Code == sqlStateDeadlock:
			// Defence in depth (e.g. a writer that bypasses the lock): retryable.
			return fmt.Errorf("%w: deadlock", domain.ErrConflict)
		case pgErr.Code == sqlStateExclusionViolation && pgErr.ConstraintName == vehicleOverlapConstraint:
			// Not retryable: picking another technician or bay cannot help.
			return domain.ErrVehicleAlreadyBooked
		case pgErr.Code == sqlStateExclusionViolation:
			return fmt.Errorf("%w: %s", domain.ErrConflict, pgErr.ConstraintName)
		case pgErr.Code == sqlStateUniqueViolation && pgErr.ConstraintName == idempotencyConstraint:
			return domain.ErrDuplicateIdempotency
		}
	}
	return err
}

const selectAppointment = `
	SELECT a.id, a.dealership_id, a.customer_id, a.vehicle_id, a.service_type_id,
	       a.technician_id, t.name, a.bay_id, b.name, lower(a.slot), upper(a.slot),
	       a.status, COALESCE(a.idempotency_key, ''), a.created_at
	FROM %s a
	JOIN technician t ON t.id = a.technician_id
	JOIN service_bay b ON b.id = a.bay_id`

func scanAppointment(row pgx.Row) (domain.Appointment, error) {
	var a domain.Appointment
	err := row.Scan(&a.ID, &a.DealershipID, &a.CustomerID, &a.VehicleID, &a.ServiceTypeID,
		&a.TechnicianID, &a.TechnicianName, &a.BayID, &a.BayName, &a.Slot.Start, &a.Slot.End,
		&a.Status, &a.IdempotencyKey, &a.CreatedAt)
	return a, notFound(err)
}

// GetAppointment implements booking.Store.
func (s *Store) GetAppointment(ctx context.Context, id uuid.UUID) (domain.Appointment, error) {
	return scanAppointment(s.pool.QueryRow(ctx, fmt.Sprintf(selectAppointment, "appointment")+` WHERE a.id = $1`, id))
}

// GetAppointmentByIdempotencyKey implements booking.Store.
func (s *Store) GetAppointmentByIdempotencyKey(ctx context.Context, key string) (domain.Appointment, error) {
	return scanAppointment(s.pool.QueryRow(ctx, fmt.Sprintf(selectAppointment, "appointment")+` WHERE a.idempotency_key = $1`, key))
}

// CancelAppointment implements booking.Store. The status guard in the UPDATE
// makes concurrent cancels safe: only one of them changes the row.
func (s *Store) CancelAppointment(ctx context.Context, id uuid.UUID) (domain.Appointment, error) {
	a, err := scanAppointment(s.pool.QueryRow(ctx,
		`WITH u AS (UPDATE appointment SET status = 'cancelled' WHERE id = $1 AND status = 'confirmed' RETURNING *)`+
			fmt.Sprintf(selectAppointment, "u"), id))
	if !errors.Is(err, domain.ErrNotFound) {
		return a, err
	}
	// Nothing updated: either it does not exist or it is already cancelled.
	if _, gerr := s.GetAppointment(ctx, id); gerr != nil {
		return a, gerr
	}
	return a, domain.ErrAlreadyCancelled
}
