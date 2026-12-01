-- 1. Idempotency keys are scoped per customer: two clients that both use the
--    key "1" must not collide, or learn that the other's key exists.
ALTER TABLE appointment DROP CONSTRAINT appointment_idempotency_key_key;
ALTER TABLE appointment
    ADD CONSTRAINT appointment_customer_idempotency_key UNIQUE (customer_id, idempotency_key);

-- 2. A booking's technician and bay must belong to the booking's dealership.
ALTER TABLE technician  ADD CONSTRAINT technician_id_dealership  UNIQUE (id, dealership_id);
ALTER TABLE service_bay ADD CONSTRAINT service_bay_id_dealership UNIQUE (id, dealership_id);
ALTER TABLE appointment
    ADD CONSTRAINT appointment_technician_dealership
        FOREIGN KEY (technician_id, dealership_id) REFERENCES technician (id, dealership_id),
    ADD CONSTRAINT appointment_bay_dealership
        FOREIGN KEY (bay_id, dealership_id) REFERENCES service_bay (id, dealership_id);
