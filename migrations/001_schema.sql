-- Schema for the service scheduler.
-- Double booking is prevented by EXCLUDE constraints on tstzrange, so the
-- guarantee holds no matter how many API replicas run.
CREATE EXTENSION IF NOT EXISTS btree_gist;

CREATE TABLE dealership (
    id         uuid PRIMARY KEY,
    name       text NOT NULL,
    timezone   text NOT NULL,           -- IANA name, e.g. Europe/London
    opens_at   time NOT NULL,
    closes_at  time NOT NULL,
    CHECK (closes_at > opens_at)
);

CREATE TABLE service_bay (
    id            uuid PRIMARY KEY,
    dealership_id uuid NOT NULL REFERENCES dealership(id),
    name          text NOT NULL,
    UNIQUE (dealership_id, name)
);

CREATE TABLE technician (
    id            uuid PRIMARY KEY,
    dealership_id uuid NOT NULL REFERENCES dealership(id),
    name          text NOT NULL,
    skills        text[] NOT NULL DEFAULT '{}'
);
CREATE INDEX technician_dealership_idx ON technician (dealership_id);

CREATE TABLE service_type (
    id               uuid PRIMARY KEY,
    name             text NOT NULL,
    duration_minutes int  NOT NULL CHECK (duration_minutes > 0),
    required_skill   text NOT NULL
);

CREATE TABLE customer (
    id    uuid PRIMARY KEY,
    name  text NOT NULL,
    email text NOT NULL UNIQUE
);

CREATE TABLE vehicle (
    id          uuid PRIMARY KEY,
    customer_id uuid NOT NULL REFERENCES customer(id),
    vin         char(17) NOT NULL UNIQUE,
    make        text NOT NULL,
    model       text NOT NULL
);

CREATE TABLE appointment (
    id              uuid PRIMARY KEY,
    dealership_id   uuid NOT NULL REFERENCES dealership(id),
    customer_id     uuid NOT NULL REFERENCES customer(id),
    vehicle_id      uuid NOT NULL REFERENCES vehicle(id),
    service_type_id uuid NOT NULL REFERENCES service_type(id),
    technician_id   uuid NOT NULL REFERENCES technician(id),
    bay_id          uuid NOT NULL REFERENCES service_bay(id),
    slot            tstzrange NOT NULL CHECK (lower_inc(slot) AND NOT upper_inc(slot) AND NOT isempty(slot)),
    status          text NOT NULL CHECK (status IN ('confirmed', 'cancelled')),
    idempotency_key text UNIQUE,
    created_at      timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT no_technician_overlap
        EXCLUDE USING gist (technician_id WITH =, slot WITH &&) WHERE (status = 'confirmed'),
    CONSTRAINT no_bay_overlap
        EXCLUDE USING gist (bay_id WITH =, slot WITH &&) WHERE (status = 'confirmed')
);
CREATE INDEX appointment_vehicle_idx ON appointment (vehicle_id);
