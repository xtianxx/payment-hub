-- +goose Up
-- One persisted outbox row per platform payment. A notification is created only
-- in the same transaction as the first reliable SUCCEEDED/FAILED result and is
-- never updated from the payment side. Delivery progress is part of this row:
-- the current attempt is identified by (id, current_attempt_number).
CREATE TABLE payment_notifications (
    id uuid PRIMARY KEY,
    payment_order_id uuid NOT NULL,
    client_id text NOT NULL,
    business_order_no text NOT NULL,
    result text NOT NULL,
    status text NOT NULL,
    attempt_count smallint NOT NULL DEFAULT 0,
    next_attempt_at timestamptz,
    current_attempt_number smallint,
    current_attempt_registered_at timestamptz,
    current_attempt_deadline timestamptz,
    current_attempt_finished_at timestamptz,
    current_attempt_confirmed boolean,
    last_failure text,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    confirmed_at timestamptz,
    CONSTRAINT payment_notifications_payment_order_key
        UNIQUE (payment_order_id),
    CONSTRAINT payment_notifications_payment_order_fk
        FOREIGN KEY (payment_order_id) REFERENCES payment_orders (id) ON DELETE RESTRICT,
    CONSTRAINT payment_notifications_client_id_check CHECK (
        char_length(client_id) BETWEEN 1 AND 64
    ),
    CONSTRAINT payment_notifications_business_order_no_check CHECK (
        char_length(business_order_no) BETWEEN 1 AND 64
    ),
    CONSTRAINT payment_notifications_result_check CHECK (
        result IN ('SUCCEEDED', 'FAILED')
    ),
    CONSTRAINT payment_notifications_status_check CHECK (
        status IN ('PENDING', 'CONFIRMED', 'EXHAUSTED')
    ),
    CONSTRAINT payment_notifications_attempt_count_check CHECK (
        attempt_count BETWEEN 0 AND 3
    ),
    CONSTRAINT payment_notifications_last_failure_check CHECK (
        last_failure IS NULL OR last_failure IN
            ('TIMEOUT', 'TRANSPORT', 'INVALID_ACK', 'UNOBSERVED', 'CONFIGURATION')
    ),
    CONSTRAINT payment_notifications_current_attempt_check CHECK (
        (
            attempt_count = 0
            AND current_attempt_number IS NULL
            AND current_attempt_registered_at IS NULL
            AND current_attempt_deadline IS NULL
            AND current_attempt_finished_at IS NULL
            AND current_attempt_confirmed IS NULL
        )
        OR (
            attempt_count > 0
            AND current_attempt_number IS NOT NULL
            AND current_attempt_number = attempt_count
            AND current_attempt_registered_at IS NOT NULL
            AND current_attempt_deadline IS NOT NULL
            AND current_attempt_deadline > current_attempt_registered_at
        )
    ),
    CONSTRAINT payment_notifications_current_attempt_finish_check CHECK (
        (
            current_attempt_finished_at IS NULL
            AND current_attempt_confirmed IS NULL
        )
        OR (
            current_attempt_finished_at IS NOT NULL
            AND current_attempt_confirmed IS NOT NULL
            AND current_attempt_finished_at >= current_attempt_registered_at
        )
    ),
    CONSTRAINT payment_notifications_confirmed_check CHECK (
        (status = 'CONFIRMED') = (
            confirmed_at IS NOT NULL
            AND current_attempt_confirmed IS TRUE
            AND current_attempt_finished_at IS NOT NULL
        )
    ),
    CONSTRAINT payment_notifications_confirmed_at_only_check CHECK (
        confirmed_at IS NULL OR status = 'CONFIRMED'
    ),
    CONSTRAINT payment_notifications_confirmed_attempt_status_check CHECK (
        current_attempt_confirmed IS NOT TRUE OR status = 'CONFIRMED'
    ),
    CONSTRAINT payment_notifications_confirmed_time_check CHECK (
        status <> 'CONFIRMED' OR confirmed_at = current_attempt_finished_at
    ),
    CONSTRAINT payment_notifications_exhausted_check CHECK (
        status <> 'EXHAUSTED' OR (
            attempt_count = 3
            AND current_attempt_confirmed IS FALSE
            AND current_attempt_finished_at IS NOT NULL
            AND next_attempt_at IS NULL
        )
    ),
    CONSTRAINT payment_notifications_pending_progress_check CHECK (
        status <> 'PENDING' OR (
            (current_attempt_finished_at IS NULL AND next_attempt_at IS NULL)
            OR (current_attempt_finished_at IS NOT NULL AND next_attempt_at IS NOT NULL)
        )
    ),
    CONSTRAINT payment_notifications_terminal_next_check CHECK (
        status = 'PENDING' OR next_attempt_at IS NULL
    )
);

-- The background loop selects ready pending rows and settles registrations whose
-- saved deadline has elapsed. Both partial indexes keep that scan bounded.
CREATE INDEX payment_notifications_pending_ready_idx
    ON payment_notifications (next_attempt_at, created_at, id)
    WHERE status = 'PENDING';

CREATE INDEX payment_notifications_pending_deadline_idx
    ON payment_notifications (current_attempt_deadline)
    WHERE status = 'PENDING' AND current_attempt_finished_at IS NULL;
