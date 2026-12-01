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

// querier is satisfied by both the pool (lock-free reads) and a transaction
// (reads inside the dealership lock).
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// LoadCapacity implements booking.Store. It takes no locks.
func (s *Store) LoadCapacity(ctx context.Context, dealershipID uuid.UUID, w domain.Interval) (domain.Capacity, error) {
	return loadCapacity(ctx, s.pool, dealershipID, w)
}

// loadCapacity reads technicians and bays with their overlapping confirmed
// bookings. The overlap filter (&&) is served by the GiST indexes that back
// the exclusion constraints.
func loadCapacity(ctx context.Context, q querier, dealershipID uuid.UUID, w domain.Interval) (domain.Capacity, error) {
	var c domain.Capacity

	rows, err := q.Query(ctx, `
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

	rows, err = q.Query(ctx, `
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

// lockDealership takes the transaction-scoped write lock for one dealership.
// Different dealerships never block each other.
const lockDealership = `SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0))`

// Reserve implements booking.Store.
//
// One short transaction per booking: take the dealership's advisory lock,
// read capacity, let the caller pick a technician and bay, insert, commit.
// Under READ COMMITTED each statement sees everything committed before it
// started, and the previous lock holder committed before releasing the lock,
// so the read is never stale and two bookings for one dealership can never
// pick the same free pair.
//
// History: the first version read capacity without the lock and only
// serialized the INSERT, retrying up to 3 times on 23P01. A burst for one slot
// then made every request pick the same "first free" pair; after 3 lost races
// requests were refused while technicians and bays were still free. Reading
// inside the lock removes that failure mode and the retry loop with it.
// Earlier still, inserts without any lock deadlocked (40P01) when they clashed
// on both the technician and bay constraints.
//
// The exclusion constraints stay as the final guarantee.
func (s *Store) Reserve(ctx context.Context, dealershipID uuid.UUID, slot domain.Interval,
	pick func(domain.Capacity) (domain.Appointment, error),
) (domain.Appointment, error) {
	var appt domain.Appointment
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, lockDealership, dealershipID); err != nil {
			return err
		}
		c, err := loadCapacity(ctx, tx, dealershipID, slot)
		if err != nil {
			return err
		}
		if appt, err = pick(c); err != nil {
			return err
		}
		return insert(ctx, tx, appt)
	})
	if err != nil {
		return domain.Appointment{}, mapWriteError(err)
	}
	return appt, nil
}

// InsertAppointment stores a fully specified appointment under the same
// dealership lock, without choosing resources. Tests use it to set up
// fixtures and to exercise the constraints directly.
func (s *Store) InsertAppointment(ctx context.Context, a domain.Appointment) error {
	return mapWriteError(pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, lockDealership, a.DealershipID); err != nil {
			return err
		}
		return insert(ctx, tx, a)
	}))
}

func insert(ctx context.Context, tx pgx.Tx, a domain.Appointment) error {
	var key *string
	if a.IdempotencyKey != "" {
		key = &a.IdempotencyKey
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO appointment (id, dealership_id, customer_id, vehicle_id, service_type_id,
		                         technician_id, bay_id, slot, status, idempotency_key, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, tstzrange($8, $9, '[)'), $10, $11, $12)`,
		a.ID, a.DealershipID, a.CustomerID, a.VehicleID, a.ServiceTypeID,
		a.TechnicianID, a.BayID, a.Slot.Start, a.Slot.End, a.Status, key, a.CreatedAt)
	return err
}

// mapWriteError translates PostgreSQL errors into domain errors. Errors that
// are not PostgreSQL errors (for example domain.ErrNoCapacity from pick) pass
// through unchanged.
func mapWriteError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case pgErr.Code == sqlStateLockNotAvailable:
			// Another writer held the dealership lock past LockTimeout. Waiting
			// longer would pile up requests: let the client retry.
			return domain.ErrUnavailable
		case pgErr.Code == sqlStateDeadlock:
			// Same-dealership bookings cannot deadlock (they are serialized).
			// Possible only for the same vehicle booked at two dealerships at once.
			return fmt.Errorf("%w: deadlock", domain.ErrConflict)
		case pgErr.Code == sqlStateExclusionViolation && pgErr.ConstraintName == vehicleOverlapConstraint:
			// Not retryable: picking another technician or bay cannot help.
			return domain.ErrVehicleAlreadyBooked
		case pgErr.Code == sqlStateExclusionViolation:
			// Technician or bay taken: impossible through Reserve, kept as a
			// safety net for writers that bypass the lock.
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
