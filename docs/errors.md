# Errors

Every error response follows [RFC 9457, Problem Details for HTTP APIs](https://www.rfc-editor.org/rfc/rfc9457) and is served as `application/problem+json`:

```json
{
  "type": "https://github.com/hlaing-dev/keyloop-challenge/blob/main/docs/errors.md#vehicle_already_booked",
  "title": "Vehicle already booked",
  "status": 409,
  "detail": "The vehicle already has confirmed appointment 3732… from 2030-01-14T10:00:00Z to 2030-01-14T11:00:00Z.",
  "code": "vehicle_already_booked",
  "conflicting_appointment_id": "3732…",
  "request_id": "055b6073-…"
}
```

| Member | Meaning |
|---|---|
| `type` | Link to the section of this page for the error. |
| `title` | Short summary; the same for every occurrence of the error. |
| `status` | The HTTP status code, repeated for logs and for clients that only keep the body. |
| `detail` | What happened this time, in plain English. Show it to a person, do not parse it. |
| `code` | Stable, machine-readable identifier. Clients switch on this. |
| `request_id` | Same as the `X-Request-ID` response header. Quote it when reporting a problem; it finds the request in the server log. |
| `errors` | Validation only: one entry per invalid input, with `pointer` (a JSON Pointer into the body, for example `#/start_time`), `parameter` (path or query) or `header`, and a `detail`. |

Successful responses are the resource itself (no envelope); clients check the HTTP status first.

## `invalid_json`

**400.** The body is not a JSON object with the documented fields (malformed JSON, an unknown field, an empty body, or data after the object). Fix the body; `detail` says what the parser found.

## `unsupported_media_type`

**415.** The request has a body that is not `Content-Type: application/json`. Send JSON with that header. (This also stops a page on another website from sending a form-like request without the browser's CORS check.)

## `payload_too_large`

**413.** The body is larger than 16 KB. A booking is a few hundred bytes.

## `validation_failed`

**400.** The request is well-formed JSON but some inputs are invalid: a value that is not a UUID, a start time that is not RFC 3339 or not a whole minute, a bad date, or an `Idempotency-Key` that is not 1 to 128 visible ASCII characters. `errors` lists every invalid input at once.

## `not_found`

**404.** The appointment, dealership, service type or vehicle does not exist (`detail` names which), or the route itself does not exist.

## `method_not_allowed`

**405.** The path exists but not for this HTTP method. The `Allow` header lists the methods that are.

## `no_capacity`

**409.** No qualified technician and service bay are both free for the whole requested slot. Try another time; `GET /v1/dealerships/{id}/availability` lists the free start times.

## `vehicle_already_booked`

**409.** The vehicle already has a confirmed appointment that overlaps the requested time, at any dealership. `conflicting_appointment_id` is that appointment (it belongs to the same customer). Pick another time or cancel the other appointment.

## `already_cancelled`

**409.** The appointment is already cancelled. Nothing changed.

## `outside_opening_hours`

**422.** The service would start before opening or end after closing, in the dealership's own time zone.

## `start_in_past`

**422.** The requested start time has already passed.

## `vehicle_not_owned_by_customer`

**422.** The vehicle does not belong to the customer in the request.

## `idempotency_key_reused`

**422.** This `Idempotency-Key` was already used by the same customer for a different request. A retry must send exactly the same body; a new booking needs a new key.

## `appointment_started`

**422.** The appointment has already started (or finished), so it can no longer be cancelled: the day's record must stay as it happened.

## `service_not_offered`

**422.** No technician at this dealership has the skill this service needs, so it can never be booked here. Unlike `no_capacity`, trying another time will not help; try another dealership. `GET /v1/service-types` shows the skill each service needs.

## `temporarily_unavailable`

**503**, with `Retry-After`. The service is busy (many bookings at the same dealership at once) or a database operation timed out. Capacity may still be free: retry after the indicated number of seconds. Retrying a booking with the same `Idempotency-Key` is safe; it never creates a second booking.

## `not_ready`

**503** from `GET /readyz` only: the database is unreachable. Load balancers use this to stop routing to the instance.

## `internal`

**500.** An unexpected error. The response says nothing more on purpose; the details are in the server log under `request_id`.
