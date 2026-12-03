-- +goose Up

-- Refund registration and Mock terminal facts. Privileges are deliberately not
-- granted here: the launcher creates the restricted runtime role and grants the
-- application boundary (column-level UPDATE only for confirmation) before or
-- after applying this migration. The maintenance role is never assumed to be
-- the application role.

-- Composite foreign keys need a unique target. This also keeps a refund's
-- amount/currency tied to the original payment snapshot, not just its client.
ALTER TABLE payment_orders
    ADD CONSTRAINT payment_orders_client_snapshot_key
    UNIQUE (client_id, id, amount, currency);

CREATE TABLE refund_orders (
    id uuid PRIMARY KEY,
    client_id text COLLATE "C" NOT NULL,
    refund_order_no text COLLATE "C" NOT NULL,
    payment_order_id uuid NOT NULL,
    amount bigint NOT NULL,
    currency text NOT NULL,
    result text NOT NULL DEFAULT 'UNKNOWN',
    registered_at timestamptz NOT NULL,
    confirmed_at timestamptz,
    CONSTRAINT refund_orders_client_id_check CHECK (
        char_length(client_id) BETWEEN 1 AND 64
        AND client_id !~ '[^A-Za-z0-9_-]'
    ),
    CONSTRAINT refund_orders_refund_order_no_check CHECK (
        char_length(refund_order_no) BETWEEN 1 AND 64
        AND refund_order_no !~ '[^A-Za-z0-9_-]'
    ),
    CONSTRAINT refund_orders_amount_check CHECK (
        amount >= 1 AND amount <= 1000000
    ),
    CONSTRAINT refund_orders_currency_check CHECK (
        currency = 'CNY'
    ),
    CONSTRAINT refund_orders_result_check CHECK (
        result IN ('UNKNOWN', 'SUCCEEDED', 'FAILED')
    ),
    CONSTRAINT refund_orders_result_confirmed_at_check CHECK (
        (result = 'UNKNOWN' AND confirmed_at IS NULL)
        OR (result IN ('SUCCEEDED', 'FAILED') AND confirmed_at IS NOT NULL)
    ),
    CONSTRAINT refund_orders_client_refund_order_no_key
        UNIQUE (client_id, refund_order_no),
    CONSTRAINT refund_orders_payment_snapshot_fk
        FOREIGN KEY (client_id, payment_order_id, amount, currency)
        REFERENCES payment_orders (client_id, id, amount, currency)
        ON DELETE RESTRICT,
    CONSTRAINT refund_orders_identity_snapshot_key
        UNIQUE (id, payment_order_id, amount, currency)
);

-- An origin payment may have at most one UNKNOWN/SUCCEEDED refund at a time.
-- Historical FAILED rows remain and do not block a new refund.
CREATE UNIQUE INDEX refund_orders_payment_active_key
    ON refund_orders (payment_order_id)
    WHERE result IN ('UNKNOWN', 'SUCCEEDED');

CREATE TABLE mock_refund_transactions (
    refund_id uuid PRIMARY KEY,
    payment_order_id uuid NOT NULL,
    amount bigint NOT NULL,
    currency text NOT NULL,
    result text NOT NULL,
    decided_at timestamptz NOT NULL,
    CONSTRAINT mock_refund_transactions_result_check CHECK (
        result IN ('SUCCEEDED', 'FAILED')
    ),
    CONSTRAINT mock_refund_transactions_refund_fk
        FOREIGN KEY (refund_id, payment_order_id, amount, currency)
        REFERENCES refund_orders (id, payment_order_id, amount, currency)
        ON DELETE RESTRICT
);

-- The Mock side may retain multiple FAILED facts for one payment, but a single
-- payment can never obtain more than one successful persistent effect.
CREATE UNIQUE INDEX mock_refund_transactions_payment_succeeded_key
    ON mock_refund_transactions (payment_order_id)
    WHERE result = 'SUCCEEDED';

-- Registration facts are immutable. A refund starts UNKNOWN; confirmation is
-- one-way and terminal. The confirmation trigger also requires the matching
-- same-ID/same-result Mock fact, so a direct UPDATE cannot release or confirm a
-- refund that has no persistent Mock decision behind it.
-- +goose StatementBegin
CREATE FUNCTION refund_orders_require_initial_unknown()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.result <> 'UNKNOWN' OR NEW.confirmed_at IS NOT NULL THEN
        RAISE EXCEPTION 'refund order must be registered as UNKNOWN without confirmation'
            USING ERRCODE = '23514',
                  CONSTRAINT = 'refund_orders_initial_unknown_check';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION refund_orders_enforce_transition()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    matching_fact boolean;
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id
        OR NEW.client_id IS DISTINCT FROM OLD.client_id
        OR NEW.refund_order_no IS DISTINCT FROM OLD.refund_order_no
        OR NEW.payment_order_id IS DISTINCT FROM OLD.payment_order_id
        OR NEW.amount IS DISTINCT FROM OLD.amount
        OR NEW.currency IS DISTINCT FROM OLD.currency
        OR NEW.registered_at IS DISTINCT FROM OLD.registered_at
    THEN
        RAISE EXCEPTION 'refund registration facts are immutable'
            USING ERRCODE = '23514',
                  CONSTRAINT = 'refund_orders_registration_immutable';
    END IF;

    IF OLD.result <> 'UNKNOWN' THEN
        RAISE EXCEPTION 'confirmed refund results are immutable'
            USING ERRCODE = '23514',
                  CONSTRAINT = 'refund_orders_terminal_immutable';
    END IF;

    IF NEW.result IS NULL
        OR NEW.result NOT IN ('SUCCEEDED', 'FAILED')
        OR NEW.confirmed_at IS NULL
    THEN
        RAISE EXCEPTION 'refund confirmation must be a terminal result with confirmation time'
            USING ERRCODE = '23514',
                  CONSTRAINT = 'refund_orders_confirmation_transition';
    END IF;

    SELECT EXISTS (
        SELECT 1
        FROM mock_refund_transactions
        WHERE refund_id = OLD.id
          AND result = NEW.result
    ) INTO matching_fact;
    IF NOT matching_fact THEN
        RAISE EXCEPTION 'refund confirmation requires a matching persistent Mock fact'
            USING ERRCODE = '23514',
                  CONSTRAINT = 'refund_orders_confirmation_fact_required';
    END IF;

    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION refund_orders_reject_delete()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'refund order facts cannot be deleted'
        USING ERRCODE = '23514',
              CONSTRAINT = 'refund_orders_delete_forbidden';
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION mock_refund_transactions_reject_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'mock refund facts are immutable terminal evidence'
        USING ERRCODE = '23514',
              CONSTRAINT = 'mock_refund_transactions_mutation_forbidden';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER refund_orders_initial_unknown
BEFORE INSERT ON refund_orders
FOR EACH ROW EXECUTE FUNCTION refund_orders_require_initial_unknown();

CREATE TRIGGER refund_orders_enforce_transition
BEFORE UPDATE ON refund_orders
FOR EACH ROW EXECUTE FUNCTION refund_orders_enforce_transition();

CREATE TRIGGER refund_orders_reject_delete
BEFORE DELETE ON refund_orders
FOR EACH ROW EXECUTE FUNCTION refund_orders_reject_delete();

CREATE TRIGGER mock_refund_transactions_reject_mutation
BEFORE UPDATE OR DELETE ON mock_refund_transactions
FOR EACH ROW EXECUTE FUNCTION mock_refund_transactions_reject_mutation();
