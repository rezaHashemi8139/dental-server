-- Employment of clinic members: a membership is active, or ended until the owner
-- restarts it (MemberService.EndEmployment, EndMyEmployment, RestartEmployment).
--
-- A membership is no longer deleted when someone stops working at a clinic: it is
-- ended (ended_at), so only active members may log in or use a session there. Every
-- start and end is kept for good in employment_events, which the app only ever adds
-- to: a trigger refuses to change or delete an event, except what a foreign key
-- does when the clinic or an account is deleted (AdminService.DeleteUser).
--
-- Memberships that exist already get one start, at the time they were added.

-- +goose Up

ALTER TABLE clinic_members
    -- When the current employment period started (the latest one, if it ended).
    ADD COLUMN employment_started_at timestamptz,
    -- Set while the employment has ended.
    ADD COLUMN ended_at              timestamptz,
    -- Who ended it: the owner, or the member themself.
    ADD COLUMN ended_by              uuid REFERENCES users (id) ON DELETE SET NULL;

UPDATE clinic_members SET employment_started_at = created_at;

ALTER TABLE clinic_members
    ALTER COLUMN employment_started_at SET NOT NULL,
    ALTER COLUMN employment_started_at SET DEFAULT now();

CREATE TABLE employment_events (
    id              uuid        PRIMARY KEY DEFAULT uuidv7(),
    clinic_id       uuid        NOT NULL REFERENCES clinics (id) ON DELETE CASCADE,
    user_id         uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    type            text        NOT NULL CHECK (type IN ('started', 'ended')),
    occurred_at     timestamptz NOT NULL DEFAULT now(),
    -- Who did it; NULL for the server, or once that account is deleted.
    actor_id        uuid        REFERENCES users (id) ON DELETE SET NULL,
    actor_type      text        NOT NULL CHECK (actor_type IN ('clinic_owner', 'employee', 'clinic_member', 'system')),
    previous_status text        NOT NULL CHECK (previous_status IN ('unspecified', 'active', 'ended')),
    new_status      text        NOT NULL CHECK (new_status IN ('active', 'ended')),
    -- Why the employment ended, as given; '' when none was given or for a start.
    reason          text        NOT NULL DEFAULT ''
);
CREATE INDEX employment_events_member_idx ON employment_events (clinic_id, user_id, occurred_at);
CREATE INDEX employment_events_user_id_idx ON employment_events (user_id);
CREATE INDEX employment_events_actor_id_idx ON employment_events (actor_id);

-- Events are never changed or deleted. A foreign key acting on the deletion of a
-- clinic or account runs from its own trigger (depth > 1): it may delete events, or
-- clear actor_id and nothing else.
-- +goose StatementBegin
CREATE FUNCTION employment_events_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF pg_trigger_depth() > 1 THEN
        IF TG_OP = 'DELETE' THEN
            RETURN OLD;
        END IF;
        IF NEW.actor_id IS NULL AND to_jsonb(NEW) - 'actor_id' = to_jsonb(OLD) - 'actor_id' THEN
            RETURN NEW;
        END IF;
    END IF;
    RAISE EXCEPTION 'employment events cannot be changed or deleted'
        USING ERRCODE = 'restrict_violation';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER employment_events_append_only
    BEFORE UPDATE OR DELETE ON employment_events
    FOR EACH ROW EXECUTE FUNCTION employment_events_append_only();

INSERT INTO employment_events (clinic_id, user_id, type, occurred_at, actor_id, actor_type, previous_status, new_status)
SELECT m.clinic_id, m.user_id, 'started', m.created_at, m.added_by,
       CASE WHEN m.added_by IS NULL THEN 'system'
            WHEN m.added_by = c.owner_id THEN 'clinic_owner'
            ELSE 'clinic_member' END,
       'unspecified', 'active'
FROM clinic_members m
JOIN clinics c ON c.id = m.clinic_id;

-- +goose Down

-- Ended memberships were deleted before employment was kept.
DELETE FROM clinic_members WHERE ended_at IS NOT NULL;

DROP TABLE employment_events;
DROP FUNCTION employment_events_append_only();

ALTER TABLE clinic_members
    DROP COLUMN ended_by,
    DROP COLUMN ended_at,
    DROP COLUMN employment_started_at;
