-- A customer's appointments are listed page by page, ordered by
-- (start time, id); this index serves both the filter and the order.
CREATE INDEX appointment_customer_start_idx ON appointment (customer_id, lower(slot), id);
