-- A vehicle can only be in one place at a time: reject overlapping confirmed
-- appointments for the same vehicle, at any dealership.
ALTER TABLE appointment
    ADD CONSTRAINT no_vehicle_overlap
        EXCLUDE USING gist (vehicle_id WITH =, slot WITH &&) WHERE (status = 'confirmed');
