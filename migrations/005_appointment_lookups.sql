-- The day schedule reads one dealership's appointments overlapping a local
-- day; a customer's list reads by customer_id (already served by the unique
-- index on (customer_id, idempotency_key), whose first column is customer_id).
CREATE INDEX appointment_dealership_slot_idx ON appointment USING gist (dealership_id, slot);
