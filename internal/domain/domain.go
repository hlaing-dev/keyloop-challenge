// Package domain holds the scheduling rules. It has no dependencies on HTTP
// or SQL so the business logic can be unit-tested in isolation.
package domain

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
)

// Sentinel errors. The HTTP layer maps these to status codes.
var (
	ErrNotFound             = errors.New("not found")
	ErrNoCapacity           = errors.New("no qualified technician and service bay are both free for the requested time")
	ErrConflict             = errors.New("resource was booked concurrently")
	ErrOutsideOpeningHours  = errors.New("requested time is outside the dealership's opening hours")
	ErrStartInPast          = errors.New("requested start time is in the past")
	ErrVehicleNotOwned      = errors.New("vehicle does not belong to the customer")
	ErrUnavailable          = errors.New("temporarily unavailable, try again shortly")
	ErrVehicleAlreadyBooked = errors.New("vehicle already has a confirmed appointment overlapping the requested time")
	ErrAlreadyCancelled     = errors.New("appointment is already cancelled")
	ErrIdempotencyMismatch  = errors.New("idempotency key was already used with a different request")
	ErrDuplicateIdempotency = errors.New("idempotency key already exists")
	ErrAppointmentStarted   = errors.New("the appointment has already started, so it can no longer be cancelled")
	ErrServiceNotOffered    = errors.New("no technician at this dealership has the skill this service needs")
)

// Typed errors carry the details a client needs to act. Each matches its
// sentinel with errors.Is, so callers can still check the sentinel.

// NotFoundError names the missing entity, for example "dealership".
type NotFoundError struct {
	Entity string
	ID     uuid.UUID
}

func (e *NotFoundError) Error() string        { return fmt.Sprintf("%s %s does not exist", e.Entity, e.ID) }
func (e *NotFoundError) Is(target error) bool { return target == ErrNotFound }

// NoCapacityError is ErrNoCapacity for a specific slot.
type NoCapacityError struct{ Slot Interval }

func (e *NoCapacityError) Error() string {
	return fmt.Sprintf("no qualified technician and service bay are both free from %s to %s",
		e.Slot.Start.UTC().Format(time.RFC3339), e.Slot.End.UTC().Format(time.RFC3339))
}
func (e *NoCapacityError) Is(target error) bool { return target == ErrNoCapacity }

// VehicleBookedError is ErrVehicleAlreadyBooked with the appointment the
// vehicle already has. That appointment belongs to the same customer (the
// vehicle's owner), so returning it reveals nothing about anyone else.
type VehicleBookedError struct {
	AppointmentID uuid.UUID
	Slot          Interval
}

func (e *VehicleBookedError) Error() string {
	return fmt.Sprintf("the vehicle already has confirmed appointment %s from %s to %s", e.AppointmentID,
		e.Slot.Start.UTC().Format(time.RFC3339), e.Slot.End.UTC().Format(time.RFC3339))
}
func (e *VehicleBookedError) Is(target error) bool { return target == ErrVehicleAlreadyBooked }

// Interval is a half-open time range [Start, End). Back-to-back intervals
// (one ends exactly when the next starts) do not overlap.
type Interval struct {
	Start time.Time
	End   time.Time
}

// Overlaps reports whether the two half-open intervals share any instant.
func (a Interval) Overlaps(b Interval) bool {
	return a.Start.Before(b.End) && b.Start.Before(a.End)
}

// Valid reports whether the interval has a positive length.
func (a Interval) Valid() bool { return a.End.After(a.Start) }

// ClockTime is a wall-clock time of day, in minutes after local midnight.
type ClockTime int

// NewClockTime builds a ClockTime from hours and minutes.
func NewClockTime(h, m int) ClockTime { return ClockTime(h*60 + m) }

// String formats the time as HH:MM.
func (c ClockTime) String() string { return fmt.Sprintf("%02d:%02d", int(c)/60, int(c)%60) }

// Dealership is a site with its own time zone and opening hours.
type Dealership struct {
	ID       uuid.UUID
	Name     string
	Location *time.Location
	Opens    ClockTime
	Closes   ClockTime
}

// LocalDay is the whole calendar day in the dealership's time zone, from
// local midnight to the next local midnight: 23 or 25 hours on the days the
// clocks change.
func (d Dealership) LocalDay(year int, month time.Month, day int) Interval {
	return Interval{
		Start: time.Date(year, month, day, 0, 0, 0, 0, d.Location),
		End:   time.Date(year, month, day+1, 0, 0, 0, 0, d.Location),
	}
}

// DayWindow returns the opening hours on the given local calendar date as an
// absolute interval. time.Date normalises DST gaps correctly.
func (d Dealership) DayWindow(year int, month time.Month, day int) Interval {
	at := func(c ClockTime) time.Time {
		return time.Date(year, month, day, int(c)/60, int(c)%60, 0, 0, d.Location)
	}
	return Interval{Start: at(d.Opens), End: at(d.Closes)}
}

// WithinOpeningHours reports whether the slot starts and ends on the same
// local day inside opening hours.
func (d Dealership) WithinOpeningHours(slot Interval) bool {
	local := slot.Start.In(d.Location)
	w := d.DayWindow(local.Year(), local.Month(), local.Day())
	return !slot.Start.Before(w.Start) && !slot.End.After(w.End)
}

// ServiceType describes a job: how long it takes and which skill it needs.
type ServiceType struct {
	ID            uuid.UUID
	Name          string
	Duration      time.Duration
	RequiredSkill string
}

// Customer owns vehicles and books appointments. Customer details are managed
// by another system (A7); the scheduler only needs to know the customer exists.
type Customer struct {
	ID   uuid.UUID
	Name string
}

// Vehicle belongs to exactly one customer.
type Vehicle struct {
	ID         uuid.UUID
	CustomerID uuid.UUID
	VIN        string
	Make       string
	Model      string
}

// Resource is a bookable thing (technician or bay) with its existing
// confirmed bookings in the window of interest.
type Resource struct {
	ID   uuid.UUID
	Name string
	Busy []Interval
}

// FreeFor reports whether none of the resource's bookings overlap the slot.
func (r Resource) FreeFor(slot Interval) bool {
	for _, b := range r.Busy {
		if b.Overlaps(slot) {
			return false
		}
	}
	return true
}

// Technician is a Resource with skills.
type Technician struct {
	Resource
	Skills []string
}

// QualifiedFor reports whether the technician has the skill.
func (t Technician) QualifiedFor(skill string) bool { return slices.Contains(t.Skills, skill) }

// Capacity is a snapshot of a dealership's technicians and bays, each with
// their confirmed bookings. Callers pass resources in a stable order (by name)
// so allocation is deterministic.
type Capacity struct {
	Technicians []Technician
	Bays        []Resource
}

// Allocation is the pair of resources chosen for a booking.
type Allocation struct {
	Technician Resource
	Bay        Resource
}

// Offers reports whether any technician here has the skill at all. When none
// has, a booking can never succeed (unlike "all qualified technicians busy").
func (c Capacity) Offers(skill string) bool {
	for _, t := range c.Technicians {
		if t.QualifiedFor(skill) {
			return true
		}
	}
	return false
}

// PickResources chooses the first qualified technician and the first bay that
// are both free for the whole slot. ok is false if no such pair exists.
// Technicians and bays are independent, so picking the first free of each is
// enough: any free technician can work in any free bay (assumption A2).
func PickResources(c Capacity, skill string, slot Interval) (a Allocation, ok bool) {
	techOK, bayOK := false, false
	for _, t := range c.Technicians {
		if t.QualifiedFor(skill) && t.FreeFor(slot) {
			a.Technician, techOK = t.Resource, true
			break
		}
	}
	for _, b := range c.Bays {
		if b.FreeFor(slot) {
			a.Bay, bayOK = b, true
			break
		}
	}
	return a, techOK && bayOK
}

// AvailableStarts lists start times on a local date, on a fixed grid from
// opening time, where the whole service fits inside opening hours and a
// qualified technician and a bay are both free. Starts before notBefore are
// skipped (you cannot book the past).
func AvailableStarts(d Dealership, year int, month time.Month, day int, st ServiceType,
	c Capacity, step time.Duration, notBefore time.Time,
) []time.Time {
	w := d.DayWindow(year, month, day)
	var out []time.Time
	for s := w.Start; !s.Add(st.Duration).After(w.End); s = s.Add(step) {
		if s.Before(notBefore) {
			continue
		}
		if _, ok := PickResources(c, st.RequiredSkill, Interval{s, s.Add(st.Duration)}); ok {
			out = append(out, s)
		}
	}
	return out
}

// Appointment statuses.
const (
	StatusConfirmed = "confirmed"
	StatusCancelled = "cancelled"
)

// Appointment is a confirmed (or cancelled) booking.
type Appointment struct {
	ID            uuid.UUID
	DealershipID  uuid.UUID
	CustomerID    uuid.UUID
	VehicleID     uuid.UUID
	ServiceTypeID uuid.UUID
	// ServiceTypeName and DealershipTimeZone are read along with the
	// appointment so a client can show it without further calls.
	ServiceTypeName    string
	DealershipTimeZone string
	TechnicianID       uuid.UUID
	TechnicianName     string
	BayID              uuid.UUID
	BayName            string
	Slot               Interval
	Status             string
	IdempotencyKey     string
	CreatedAt          time.Time
}
