-- Push notifications to the browsers of patients about their appointments
-- (internal/service/patient_push.go).

-- +goose Up

-- The browsers that patients allowed notifications in, each for the mobile number that was
-- logged in with there.
CREATE TABLE patient_push_subscriptions (
    id           uuid        PRIMARY KEY DEFAULT uuidv7(),
    -- The address and the keys the browser gave. Secret: whoever has them can send to it.
    endpoint     text        NOT NULL UNIQUE,
    p256dh       bytea       NOT NULL,
    auth         bytea       NOT NULL,
    -- 09xxxxxxxxx.
    mobile       text        NOT NULL,
    -- The session that registered it last: its logout removes the browser.
    session_id   uuid        REFERENCES patient_sessions (id) ON DELETE SET NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    -- When the portal was last opened there with a session.
    confirmed_at timestamptz NOT NULL,
    CONSTRAINT patient_push_subscriptions_p256dh_len CHECK (octet_length(p256dh) = 65),
    CONSTRAINT patient_push_subscriptions_auth_len CHECK (octet_length(auth) = 16),
    CONSTRAINT patient_push_subscriptions_mobile_format CHECK (mobile ~ '^09[0-9]{9}$')
);
CREATE INDEX patient_push_subscriptions_mobile_idx ON patient_push_subscriptions (mobile);
CREATE INDEX patient_push_subscriptions_session_id_idx ON patient_push_subscriptions (session_id);

-- Messages still to be sent, at most one for an appointment: written together with the change
-- they tell about, and deleted once sent. What a message says is read when it is sent.
CREATE TABLE patient_push_messages (
    appointment_id  uuid        PRIMARY KEY REFERENCES appointments (id) ON DELETE CASCADE,
    kind            text        NOT NULL,
    created_at      timestamptz NOT NULL,
    attempts        integer     NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL,
    CONSTRAINT patient_push_messages_kind CHECK (kind IN ('booked', 'moved', 'canceled', 'reminder'))
);

-- Which appointments need no reminder any more for a day (in Iran): the patient was told.
CREATE TABLE appointment_reminders (
    appointment_id uuid NOT NULL REFERENCES appointments (id) ON DELETE CASCADE,
    day            date NOT NULL,
    PRIMARY KEY (appointment_id, day)
);

-- The appointments of a day, at every clinic.
CREATE INDEX appointments_scheduled_at_idx ON appointments (scheduled_at) WHERE deleted_at IS NULL;

-- +goose Down

DROP INDEX appointments_scheduled_at_idx;
DROP TABLE appointment_reminders;
DROP TABLE patient_push_messages;
DROP TABLE patient_push_subscriptions;
