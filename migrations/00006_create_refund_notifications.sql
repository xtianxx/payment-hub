-- +goose Up

-- Refund notification outbox. A row is created only in the same transaction as
-- the first reliable transition of a refund to SUCCEEDED. It deliberately does
-- not reuse payment_notifications: that table is keyed by the original payment
-- and its result contract. Privileges are not granted here; the launcher owns
-- the restricted runtime role and grants only the delivery-progress columns.

-- The composite foreign key below needs an exact five-column unique target.
-- This also pins the notification's client, refund order number, origin payment
-- and result to one persisted refund row; the existing payment snapshot foreign
-- key on refund_orders keeps amount and currency tied to that payment.
ALTER TABLE refund_orders
    ADD CONSTRAINT refund_orders_notification_identity_key
    UNIQUE (id, client_id, refund_order_no, payment_order_id, result);

CREATE TABLE refund_notifications (
    id uuid PRIMARY KEY,
    refund_id uuid NOT NULL,
    payment_order_id uuid NOT NULL,
    client_id text COLLATE "C" NOT NULL,
    refund_order_no text COLLATE "C" NOT NULL,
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
    CONSTRAINT refund_notifications_refund_id_key
        UNIQUE (refund_id),
    CONSTRAINT refund_notifications_refund_fk
        FOREIGN KEY (refund_id, client_id, refund_order_no, payment_order_id, result)
        REFERENCES refund_orders (id, client_id, refund_order_no, payment_order_id, result)
        ON DELETE RESTRICT,
    CONSTRAINT refund_notifications_client_id_check CHECK (
        char_length(client_id) BETWEEN 1 AND 64
    ),
    CONSTRAINT refund_notifications_refund_order_no_check CHECK (
        char_length(refund_order_no) BETWEEN 1 AND 64
    ),
    CONSTRAINT refund_notifications_result_check CHECK (
        result IN ('SUCCEEDED')
    ),
    CONSTRAINT refund_notifications_status_check CHECK (
        status IN ('PENDING', 'CONFIRMED', 'EXHAUSTED')
    ),
    CONSTRAINT refund_notifications_attempt_count_check CHECK (
        attempt_count BETWEEN 0 AND 3
    ),
    CONSTRAINT refund_notifications_last_failure_check CHECK (
        last_failure IS NULL OR last_failure IN
            ('TIMEOUT', 'TRANSPORT', 'INVALID_ACK', 'UNOBSERVED', 'CONFIGURATION')
    ),
    CONSTRAINT refund_notifications_current_attempt_check CHECK (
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
    CONSTRAINT refund_notifications_current_attempt_finish_check CHECK (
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
    CONSTRAINT refund_notifications_confirmed_check CHECK (
        (status = 'CONFIRMED') = (
            confirmed_at IS NOT NULL
            AND current_attempt_confirmed IS TRUE
            AND current_attempt_finished_at IS NOT NULL
        )
    ),
    CONSTRAINT refund_notifications_confirmed_at_only_check CHECK (
        confirmed_at IS NULL OR status = 'CONFIRMED'
    ),
    CONSTRAINT refund_notifications_confirmed_attempt_status_check CHECK (
        current_attempt_confirmed IS NOT TRUE OR status = 'CONFIRMED'
    ),
    CONSTRAINT refund_notifications_confirmed_time_check CHECK (
        status <> 'CONFIRMED' OR confirmed_at = current_attempt_finished_at
    ),
    CONSTRAINT refund_notifications_exhausted_check CHECK (
        status <> 'EXHAUSTED' OR (
            attempt_count = 3
            AND current_attempt_confirmed IS FALSE
            AND current_attempt_finished_at IS NOT NULL
            AND next_attempt_at IS NULL
        )
    ),
    -- A finished attempt may schedule a retry only while attempt budget
    -- remains. A settled third failure must instead be EXHAUSTED, which the
    -- exhausted check requires to have no next attempt.
    CONSTRAINT refund_notifications_pending_progress_check CHECK (
        status <> 'PENDING' OR (
            (current_attempt_finished_at IS NULL AND next_attempt_at IS NULL)
            OR (
                current_attempt_finished_at IS NOT NULL
                AND next_attempt_at IS NOT NULL
                AND attempt_count < 3
            )
        )
    ),
    CONSTRAINT refund_notifications_terminal_next_check CHECK (
        status = 'PENDING' OR next_attempt_at IS NULL
    )
);

-- The refund delivery loop selects ready pending rows and settles registrations
-- whose saved deadline has elapsed. Both partial indexes keep that scan bounded.
CREATE INDEX refund_notifications_pending_ready_idx
    ON refund_notifications (next_attempt_at, created_at, id)
    WHERE status = 'PENDING';

CREATE INDEX refund_notifications_pending_deadline_idx
    ON refund_notifications (current_attempt_deadline)
    WHERE status = 'PENDING' AND current_attempt_finished_at IS NULL;
