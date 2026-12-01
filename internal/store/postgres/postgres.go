// Package postgres is the production booking.Store, backed by PostgreSQL.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hlaing-dev/keyloop-challenge/internal/booking"
	"github.com/hlaing-dev/keyloop-challenge/internal/domain"
	"github.com/hlaing-dev/keyloop-challenge/migrations"
)

const (
	sqlStateExclusionViolation = "23P01"
	sqlStateUniqueViolation    = "23505"
	sqlStateDeadlock           = "40P01"
	sqlStateLockNotAvailable   = "55P03" // lock_timeout expired
	sqlStateQueryCanceled      = "57014" // statement_timeout expired (or the query was cancelled)
	idempotencyConstraint      = "appointment_customer_idempotency_key"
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

// DefaultMaxWritersPerDealership is how many bookings for one dealership may
// hold a pooled connection at once, per process. Bookings for a dealership
// run one at a time anyway (advisory lock), so more would only take
// connections that other dealerships and reads need. Further bookings wait in
// memory, without a connection, for at most LockTimeout, then get
// domain.ErrUnavailable (503). Keep it well below the pool size.
const DefaultMaxWritersPerDealership = 4

// Store implements booking.Store.
type Store struct {
	pool    *pgxpool.Pool
	writers *writerGate
}

// Option configures a Store.
type Option func(*Store)

// WithMaxWritersPerDealership overrides DefaultMaxWritersPerDealership.
func WithMaxWritersPerDealership(n int) Option {
	return func(s *Store) { s.writers.size = n }
}

// New wraps a pool.
func New(pool *pgxpool.Pool, opts ...Option) *Store {
	s := &Store{pool: pool, writers: &writerGate{size: DefaultMaxWritersPerDealership, wait: LockTimeout}}
	for _, o := range opts {
		o(s)
	}
	return s
}

// writerGate is one counting semaphore per dealership. Semaphores are created
// on first use and kept: one small channel per dealership.
type writerGate struct {
	size int
	wait time.Duration
	mu   sync.Mutex
	sems map[uuid.UUID]chan struct{}
}

// enter waits up to g.wait for a slot; it reports false on timeout or when
// ctx ends first.
func (g *writerGate) enter(ctx context.Context, id uuid.UUID) bool {
	g.mu.Lock()
	if g.sems == nil {
		g.sems = map[uuid.UUID]chan struct{}{}
	}
	sem, ok := g.sems[id]
	if !ok {
		sem = make(chan struct{}, g.size)
		g.sems[id] = sem
	}
	g.mu.Unlock()

	timer := time.NewTimer(g.wait)
	defer timer.Stop()
	select {
	case sem <- struct{}{}:
		return true
	case <-timer.C:
		return false
	case <-ctx.Done():
		return false
	}
}

func (g *writerGate) leave(id uuid.UUID) {
	g.mu.Lock()
	sem := g.sems[id]
	g.mu.Unlock()
	<-sem
}

// Ping checks connectivity (readiness probe).
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// Migrate applies embedded migrations once each, in lexical order, each in
// its own transaction. A session advisory lock makes concurrent starts safe:
// one replica migrates, the others wait and then find nothing to do.
//
// Migrations run on a dedicated connection taken out of the pool, with the
// request timeouts (lock_timeout, statement_timeout) switched off: waiting for
// another replica's migration, or slow DDL on a large table, must not fail
// start-up. The caller's context still bounds the whole run. The connection is
// closed afterwards, which also releases the lock, so the relaxed settings
// never reach a request.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	pc, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	conn := pc.Hijack()
	defer conn.Close(context.WithoutCancel(ctx)) //nolint:errcheck

	if _, err := conn.Exec(ctx, `SET lock_timeout = 0`); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, `SET statement_timeout = 0`); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrationLockID); err != nil {
		return err
	}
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

// SeedDemoData inserts the demo dealership, staff, service types, customers
// and vehicles. It is idempotent and is not a migration: production databases
// never get demo rows. cmd/api runs it only when SEED_DEMO_DATA=true.
func SeedDemoData(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := pool.Exec(ctx, migrations.DemoSeed)
	return err
}

// mapReadError translates errors of reads and of the single-row cancel
// update: no rows becomes domain.ErrNotFound; a statement or lock timeout, or
// a deadlock, becomes domain.ErrUnavailable, so the client gets a 503 it can
// retry instead of a 500.
func mapReadError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrNotFound
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case sqlStateQueryCanceled, sqlStateLockNotAvailable, sqlStateDeadlock:
			return domain.ErrUnavailable
		}
	}
	return err
}

const selectDealership = `
	SELECT id, name, timezone,
	       (EXTRACT(HOUR FROM opens_at) * 60 + EXTRACT(MINUTE FROM opens_at))::int,
	       (EXTRACT(HOUR FROM closes_at) * 60 + EXTRACT(MINUTE FROM closes_at))::int
	FROM dealership`

// locations caches time zones by name: time.LoadLocation reads and parses
// the zone data each time, and every dealership row needs one.
var locations sync.Map // string -> *time.Location

func location(name string) (*time.Location, error) {
	if loc, ok := locations.Load(name); ok {
		return loc.(*time.Location), nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, err
	}
	locations.Store(name, loc)
	return loc, nil
}

func scanDealership(row pgx.Row) (domain.Dealership, error) {
	var (
		d             domain.Dealership
		tz            string
		opens, closes int
	)
	if err := row.Scan(&d.ID, &d.Name, &tz, &opens, &closes); err != nil {
		return d, err
	}
	loc, err := location(tz)
	if err != nil {
		return d, fmt.Errorf("dealership %s has invalid timezone %q: %w", d.ID, tz, err)
	}
	d.Location, d.Opens, d.Closes = loc, domain.ClockTime(opens), domain.ClockTime(closes)
	return d, nil
}

// GetDealership implements booking.Store.
func (s *Store) GetDealership(ctx context.Context, id uuid.UUID) (domain.Dealership, error) {
	d, err := scanDealership(s.pool.QueryRow(ctx, selectDealership+` WHERE id = $1`, id))
	return d, mapReadError(err)
}

// ListDealerships implements booking.Store.
func (s *Store) ListDealerships(ctx context.Context) ([]domain.Dealership, error) {
	rows, err := s.pool.Query(ctx, selectDealership+` ORDER BY name, id`)
	if err != nil {
		return nil, mapReadError(err)
	}
	defer rows.Close()
	out := []domain.Dealership{}
	for rows.Next() {
		d, err := scanDealership(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, mapReadError(rows.Err())
}

// ListServiceTypes implements booking.Store.
func (s *Store) ListServiceTypes(ctx context.Context) ([]domain.ServiceType, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, name, duration_minutes, required_skill FROM service_type ORDER BY name, id`)
	if err != nil {
		return nil, mapReadError(err)
	}
	defer rows.Close()
	out := []domain.ServiceType{}
	for rows.Next() {
		var (
			st      domain.ServiceType
			minutes int
		)
		if err := rows.Scan(&st.ID, &st.Name, &minutes, &st.RequiredSkill); err != nil {
			return nil, err
		}
		st.Duration = time.Duration(minutes) * time.Minute
		out = append(out, st)
	}
	return out, mapReadError(rows.Err())
}

// GetCustomer implements booking.Store.
func (s *Store) GetCustomer(ctx context.Context, id uuid.UUID) (domain.Customer, error) {
	var c domain.Customer
	err := s.pool.QueryRow(ctx, `SELECT id, name FROM customer WHERE id = $1`, id).Scan(&c.ID, &c.Name)
	return c, mapReadError(err)
}

// ListVehicles implements booking.Store.
func (s *Store) ListVehicles(ctx context.Context, customerID uuid.UUID) ([]domain.Vehicle, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, customer_id, vin, make, model FROM vehicle WHERE customer_id = $1 ORDER BY make, model, id`, customerID)
	if err != nil {
		return nil, mapReadError(err)
	}
	defer rows.Close()
	out := []domain.Vehicle{}
	for rows.Next() {
		var v domain.Vehicle
		if err := rows.Scan(&v.ID, &v.CustomerID, &v.VIN, &v.Make, &v.Model); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, mapReadError(rows.Err())
}

// GetServiceType implements booking.Store.
func (s *Store) GetServiceType(ctx context.Context, id uuid.UUID) (domain.ServiceType, error) {
	var (
		st      domain.ServiceType
		minutes int
	)
	err := s.pool.QueryRow(ctx, `SELECT id, name, duration_minutes, required_skill FROM service_type WHERE id = $1`, id).
		Scan(&st.ID, &st.Name, &minutes, &st.RequiredSkill)
	st.Duration = time.Duration(minutes) * time.Minute
	return st, mapReadError(err)
}

// GetVehicle implements booking.Store.
func (s *Store) GetVehicle(ctx context.Context, id uuid.UUID) (domain.Vehicle, error) {
	var v domain.Vehicle
	err := s.pool.QueryRow(ctx, `SELECT id, customer_id, vin, make, model FROM vehicle WHERE id = $1`, id).
		Scan(&v.ID, &v.CustomerID, &v.VIN, &v.Make, &v.Model)
	return v, mapReadError(err)
}

// querier is satisfied by both the pool (lock-free reads) and a transaction
// (reads inside the dealership lock).
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// LoadCapacity implements booking.Store. It takes no locks.
func (s *Store) LoadCapacity(ctx context.Context, dealershipID uuid.UUID, w domain.Interval) (domain.Capacity, error) {
	c, err := loadCapacity(ctx, s.pool, dealershipID, w)
	return c, mapReadError(err)
}

// loadCapacity reads technicians and bays with their overlapping confirmed
// bookings, both ordered by name. The overlap filter (&&) is served by the
// GiST indexes that back the exclusion constraints.
func loadCapacity(ctx context.Context, q querier, dealershipID uuid.UUID, w domain.Interval) (domain.Capacity, error) {
	techs, err := loadTechnicians(ctx, q, dealershipID, w)
	if err != nil {
		return domain.Capacity{}, err
	}
	bays, err := loadBays(ctx, q, dealershipID, w)
	if err != nil {
		return domain.Capacity{}, err
	}
	return domain.Capacity{Technicians: techs, Bays: bays}, nil
}

func loadTechnicians(ctx context.Context, q querier, dealershipID uuid.UUID, w domain.Interval) ([]domain.Technician, error) {
	rows, err := q.Query(ctx, `
		SELECT t.id, t.name, t.skills, lower(a.slot), upper(a.slot)
		FROM technician t
		LEFT JOIN appointment a
		  ON a.technician_id = t.id AND a.status = 'confirmed' AND a.slot && tstzrange($2, $3, '[)')
		WHERE t.dealership_id = $1
		ORDER BY t.name, t.id, lower(a.slot)`, dealershipID, w.Start, w.End)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Technician
	for rows.Next() {
		var (
			id         uuid.UUID
			name       string
			skills     []string
			start, end *time.Time
		)
		if err := rows.Scan(&id, &name, &skills, &start, &end); err != nil {
			return nil, err
		}
		if n := len(out); n == 0 || out[n-1].ID != id {
			out = append(out, domain.Technician{Resource: domain.Resource{ID: id, Name: name}, Skills: skills})
		}
		if start != nil {
			t := &out[len(out)-1]
			t.Busy = append(t.Busy, domain.Interval{Start: *start, End: *end})
		}
	}
	return out, rows.Err()
}

func loadBays(ctx context.Context, q querier, dealershipID uuid.UUID, w domain.Interval) ([]domain.Resource, error) {
	rows, err := q.Query(ctx, `
		SELECT b.id, b.name, lower(a.slot), upper(a.slot)
		FROM service_bay b
		LEFT JOIN appointment a
		  ON a.bay_id = b.id AND a.status = 'confirmed' AND a.slot && tstzrange($2, $3, '[)')
		WHERE b.dealership_id = $1
		ORDER BY b.name, b.id, lower(a.slot)`, dealershipID, w.Start, w.End)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Resource
	for rows.Next() {
		var (
			id         uuid.UUID
			name       string
			start, end *time.Time
		)
		if err := rows.Scan(&id, &name, &start, &end); err != nil {
			return nil, err
		}
		if n := len(out); n == 0 || out[n-1].ID != id {
			out = append(out, domain.Resource{ID: id, Name: name})
		}
		if start != nil {
			b := &out[len(out)-1]
			b.Busy = append(b.Busy, domain.Interval{Start: *start, End: *end})
		}
	}
	return out, rows.Err()
}

// lockDealership takes the transaction-scoped write lock for one dealership.
// Different dealerships never block each other.
const lockDealership = `SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0))`

// Reserve implements booking.Store.
//
// One short transaction per booking: take the dealership's advisory lock,
// check the idempotency key, read capacity, let the caller pick a technician
// and bay, insert, commit. Under READ COMMITTED each statement sees everything
// committed before it started, and the previous lock holder committed before
// releasing the lock, so the read is never stale and two bookings for one
// dealership never pick the same free pair. The exclusion constraints remain
// the final guarantee.
func (s *Store) Reserve(ctx context.Context, r booking.ReserveRequest) (domain.Appointment, error) {
	if !s.writers.enter(ctx, r.DealershipID) {
		if err := ctx.Err(); err != nil {
			return domain.Appointment{}, err
		}
		return domain.Appointment{}, domain.ErrUnavailable
	}
	defer s.writers.leave(r.DealershipID)

	var appt domain.Appointment
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, lockDealership, r.DealershipID); err != nil {
			return err
		}
		if r.IdempotencyKey != "" {
			var exists bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM appointment WHERE customer_id = $1 AND idempotency_key = $2)`,
				r.CustomerID, r.IdempotencyKey).Scan(&exists); err != nil {
				return err
			}
			if exists {
				return domain.ErrDuplicateIdempotency
			}
		}
		c, err := loadCapacity(ctx, tx, r.DealershipID, r.Slot)
		if err != nil {
			return err
		}
		if appt, err = r.Pick(c); err != nil {
			return err
		}
		return insert(ctx, tx, appt)
	})
	if err != nil {
		err = mapWriteError(err)
		if errors.Is(err, domain.ErrVehicleAlreadyBooked) {
			return domain.Appointment{}, s.vehicleConflict(ctx, appt, err)
		}
		return domain.Appointment{}, err
	}
	return appt, nil
}

// vehicleConflict finds the confirmed appointment that blocked a booking for
// the same vehicle, so the client can be told which one. If it cannot be
// read (for example it was cancelled meanwhile), the plain error is returned.
func (s *Store) vehicleConflict(ctx context.Context, a domain.Appointment, plain error) error {
	var c domain.VehicleBookedError
	err := s.pool.QueryRow(ctx, `
		SELECT id, lower(slot), upper(slot) FROM appointment
		WHERE vehicle_id = $1 AND status = 'confirmed' AND slot && tstzrange($2, $3, '[)')
		ORDER BY lower(slot) LIMIT 1`, a.VehicleID, a.Slot.Start, a.Slot.End).
		Scan(&c.AppointmentID, &c.Slot.Start, &c.Slot.End)
	if err != nil {
		return plain
	}
	return &c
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
// are not PostgreSQL errors (for example domain.ErrNoCapacity from Pick) pass
// through unchanged.
func mapWriteError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case pgErr.Code == sqlStateLockNotAvailable, pgErr.Code == sqlStateQueryCanceled:
			// Another writer held the dealership lock past LockTimeout, or a
			// statement ran past StatementTimeout. Waiting longer would pile up
			// requests: let the client retry.
			return domain.ErrUnavailable
		case pgErr.Code == sqlStateDeadlock:
			// Unreachable through Reserve: each transaction makes one insert
			// under one dealership lock, so there is no lock cycle. Mapped so
			// that a future writer which breaks that rule fails as a retryable
			// 503, not a 500.
			return fmt.Errorf("%w: deadlock", domain.ErrConflict)
		case pgErr.Code == sqlStateExclusionViolation && pgErr.ConstraintName == vehicleOverlapConstraint:
			// Not retryable: picking another technician or bay cannot help.
			return domain.ErrVehicleAlreadyBooked
		case pgErr.Code == sqlStateExclusionViolation:
			// Technician or bay taken: impossible through Reserve (the read
			// happens under the lock). Kept for writers that bypass the lock.
			return fmt.Errorf("%w: %s", domain.ErrConflict, pgErr.ConstraintName)
		case pgErr.Code == sqlStateUniqueViolation && pgErr.ConstraintName == idempotencyConstraint:
			return domain.ErrDuplicateIdempotency
		}
	}
	return err
}

const selectAppointment = `
	SELECT a.id, a.dealership_id, d.timezone, a.customer_id, a.vehicle_id, a.service_type_id, st.name,
	       a.technician_id, t.name, a.bay_id, b.name, lower(a.slot), upper(a.slot),
	       a.status, COALESCE(a.idempotency_key, ''), a.created_at
	FROM %s a
	JOIN dealership d ON d.id = a.dealership_id
	JOIN service_type st ON st.id = a.service_type_id
	JOIN technician t ON t.id = a.technician_id
	JOIN service_bay b ON b.id = a.bay_id`

func scanAppointment(row pgx.Row) (domain.Appointment, error) {
	var a domain.Appointment
	err := row.Scan(&a.ID, &a.DealershipID, &a.DealershipTimeZone, &a.CustomerID, &a.VehicleID, &a.ServiceTypeID, &a.ServiceTypeName,
		&a.TechnicianID, &a.TechnicianName, &a.BayID, &a.BayName, &a.Slot.Start, &a.Slot.End,
		&a.Status, &a.IdempotencyKey, &a.CreatedAt)
	return a, mapReadError(err)
}

// GetAppointment implements booking.Store.
func (s *Store) GetAppointment(ctx context.Context, id uuid.UUID) (domain.Appointment, error) {
	return scanAppointment(s.pool.QueryRow(ctx, fmt.Sprintf(selectAppointment, "appointment")+` WHERE a.id = $1`, id))
}

// GetAppointmentByIdempotencyKey implements booking.Store.
func (s *Store) GetAppointmentByIdempotencyKey(ctx context.Context, customerID uuid.UUID, key string) (domain.Appointment, error) {
	return scanAppointment(s.pool.QueryRow(ctx, fmt.Sprintf(selectAppointment, "appointment")+
		` WHERE a.customer_id = $1 AND a.idempotency_key = $2`, customerID, key))
}

// ListAppointments implements booking.Store. The WHERE clause is built only
// from the fixed fragments below with numbered parameters; no value is ever
// written into the SQL text.
func (s *Store) ListAppointments(ctx context.Context, f booking.AppointmentFilter) ([]domain.Appointment, error) {
	var (
		where []string
		args  []any
	)
	param := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	if f.DealershipID != uuid.Nil {
		where = append(where, "a.dealership_id = "+param(f.DealershipID))
	}
	if f.Status != "" {
		where = append(where, "a.status = "+param(f.Status))
	}
	if !f.Overlapping.Start.IsZero() {
		where = append(where, "a.slot && tstzrange("+param(f.Overlapping.Start)+", "+param(f.Overlapping.End)+", '[)')")
	}
	query := fmt.Sprintf(selectAppointment, "appointment")
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	rows, err := s.pool.Query(ctx, query+" ORDER BY lower(a.slot), t.name, a.id", args...)
	if err != nil {
		return nil, mapReadError(err)
	}
	defer rows.Close()
	out := []domain.Appointment{}
	for rows.Next() {
		a, err := scanAppointment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, mapReadError(rows.Err())
}

// ListCustomerAppointments implements booking.Store. Keyset paging on
// (start, id), served by the index in migration 006.
func (s *Store) ListCustomerAppointments(ctx context.Context, customerID uuid.UUID, after *booking.AppointmentCursor, limit int) ([]domain.Appointment, error) {
	query := fmt.Sprintf(selectAppointment, "appointment") + ` WHERE a.customer_id = $1`
	args := []any{customerID}
	if after != nil {
		query += ` AND (lower(a.slot), a.id) > ($2, $3)`
		args = append(args, after.Start, after.ID)
	}
	args = append(args, limit)
	rows, err := s.pool.Query(ctx, query+fmt.Sprintf(` ORDER BY lower(a.slot), a.id LIMIT $%d`, len(args)), args...)
	if err != nil {
		return nil, mapReadError(err)
	}
	defer rows.Close()
	out := []domain.Appointment{}
	for rows.Next() {
		a, err := scanAppointment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, mapReadError(rows.Err())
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
