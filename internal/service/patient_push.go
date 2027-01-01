package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/webpush"
)

// Push messages to the browsers of patients about their appointments (see GetPushKey in
// proto/dental/v1/patient_portal.proto). SyncService.Push queues a message in the transaction
// that changes the appointment (queueAppointmentPush); RunPatientPush queues the reminders and
// sends everything afterwards, so a push service never holds up a clinic.

// PushSender sends one message to one browser; see webpush.Client.
type PushSender interface {
	PublicKey() string
	Send(ctx context.Context, s webpush.Subscription, message []byte, ttl time.Duration) error
}

const (
	pushInterval = 10 * time.Second
	// For one round, with every push service slow.
	pushTimeout = 5 * time.Minute
	pushBatch   = 100
	// How many messages are sent at the same time.
	pushParallel = 8
	// How old a change may be when the server hears of it, and a message when it is sent.
	pushMaxAge = time.Hour
	// A push service keeps a message no longer for a browser that is offline.
	pushMaxTTL = 24 * time.Hour
	// A browser is forgotten so long after the portal was last opened in it.
	pushSubscriptionTTL = 90 * 24 * time.Hour
	// maxPushSubscriptions is how many browsers one number can have.
	maxPushSubscriptions = 10

	// Reminders are queued from this hour in Iran on the day before, and not in the night if
	// the server was down then.
	reminderHour    = 18
	reminderEndHour = 22

	pushBooked   = "booked"
	pushMoved    = "moved"
	pushCanceled = "canceled"
	pushReminder = "reminder"
)

// pushRetries is how long a message waits after each attempt that failed.
var pushRetries = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}

func (s *PatientPortalService) GetPushKey(_ context.Context, _ *dentalv1.PatientPortalServiceGetPushKeyRequest) (*dentalv1.PatientPortalServiceGetPushKeyResponse, error) {
	if s.d.PatientPush == nil {
		return nil, fail(connect.CodeFailedPrecondition, reasonPushUnavailable)
	}
	return &dentalv1.PatientPortalServiceGetPushKeyResponse{PublicKey: s.d.PatientPush.PublicKey()}, nil
}

func (s *PatientPortalService) SavePushSubscription(ctx context.Context, req *dentalv1.PatientPortalServiceSavePushSubscriptionRequest) (*dentalv1.PatientPortalServiceSavePushSubscriptionResponse, error) {
	if s.d.PatientPush == nil {
		return nil, fail(connect.CodeFailedPrecondition, reasonPushUnavailable)
	}
	subscription := webpush.Subscription{Endpoint: req.GetEndpoint(), P256DH: req.GetP256Dh(), Auth: req.GetAuth()}
	if subscription.Check() != nil {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	session, now := patientSessionFrom(ctx), s.d.Now()
	if err := pgx.BeginFunc(ctx, s.d.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO patient_push_subscriptions (endpoint, p256dh, auth, mobile, session_id, created_at, confirmed_at)
			VALUES ($1, $2, $3, $4, $5, $6, $6)
			ON CONFLICT (endpoint) DO UPDATE SET
				p256dh = EXCLUDED.p256dh, auth = EXCLUDED.auth, mobile = EXCLUDED.mobile,
				session_id = EXCLUDED.session_id, confirmed_at = EXCLUDED.confirmed_at`,
			subscription.Endpoint, subscription.P256DH, subscription.Auth, session.Mobile, session.ID, now); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			DELETE FROM patient_push_subscriptions WHERE id IN (
				SELECT id FROM patient_push_subscriptions WHERE mobile = $1
				ORDER BY endpoint = $2 DESC, confirmed_at DESC, id DESC OFFSET $3)`,
			session.Mobile, subscription.Endpoint, maxPushSubscriptions)
		return err
	}); err != nil {
		return nil, internal(err)
	}
	return &dentalv1.PatientPortalServiceSavePushSubscriptionResponse{}, nil
}

func (s *PatientPortalService) DeletePushSubscription(ctx context.Context, req *dentalv1.PatientPortalServiceDeletePushSubscriptionRequest) (*dentalv1.PatientPortalServiceDeletePushSubscriptionResponse, error) {
	if _, err := s.d.DB.Exec(ctx, `DELETE FROM patient_push_subscriptions WHERE endpoint = $1 AND mobile = $2`,
		req.GetEndpoint(), patientSessionFrom(ctx).Mobile); err != nil {
		return nil, internal(err)
	}
	return &dentalv1.PatientPortalServiceDeletePushSubscriptionResponse{}, nil
}

// appointmentState is what a stored change of an appointment is told by. All zero before the
// server first received it.
type appointmentState struct {
	PatientID              pgtype.UUID
	ScheduledAt, DeletedAt pgtype.Timestamptz
	Status                 string
}

// planned is whether the patient has the appointment.
func (a appointmentState) planned() bool { return a.PatientID.Valid && !a.DeletedAt.Valid }

// appointmentPushKind is what to tell the patient about a change, or "" for nothing: only about
// visits still to come, and not when anything but the time changed.
func appointmentPushKind(before, after appointmentState, now time.Time) string {
	if !after.ScheduledAt.Time.After(now) || after.Status != appointmentStatusNames[dentalv1.AppointmentStatus_APPOINTMENT_STATUS_SCHEDULED] {
		return ""
	}
	had := before.planned() && before.PatientID == after.PatientID
	switch {
	case had && !after.planned():
		return pushCanceled
	case !had && after.planned():
		return pushBooked
	case had && !before.ScheduledAt.Time.Equal(after.ScheduledAt.Time):
		return pushMoved
	}
	return ""
}

// hasPushSubscription is true for a patient p whose number may have a browser. Rough, for an
// index: the worker compares the spelling (portalMobile).
const hasPushSubscription = `EXISTS (SELECT 1 FROM patient_push_subscriptions s WHERE s.mobile = '0' || right(p.phone, 10))`

// queueAppointmentPush queues the message about a change of an appointment that was made at
// changedAt, if there is anything to tell and anybody to tell it to.
func queueAppointmentPush(ctx context.Context, tx pgx.Tx, id pgtype.UUID, before, after appointmentState, changedAt, now time.Time) error {
	kind := appointmentPushKind(before, after, now)
	if kind == "" || now.Sub(changedAt) > pushMaxAge {
		return nil
	}
	if kind == pushCanceled {
		// Booked and canceled before the patient heard of it: nothing to tell.
		tag, err := tx.Exec(ctx, `DELETE FROM patient_push_messages WHERE appointment_id = $1 AND kind = $2`, id, pushBooked)
		if err != nil || tag.RowsAffected() > 0 {
			return err
		}
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO patient_push_messages AS m (appointment_id, kind, created_at, next_attempt_at)
		SELECT $1, $2, $3, $3 FROM patients p WHERE p.id = $4 AND `+hasPushSubscription+`
		ON CONFLICT (appointment_id) DO UPDATE SET
			-- Moved before the patient heard of the booking: it is still new to them.
			kind = CASE WHEN m.kind = '`+pushBooked+`' AND EXCLUDED.kind = '`+pushMoved+`' THEN m.kind ELSE EXCLUDED.kind END,
			created_at = EXCLUDED.created_at, attempts = 0, next_attempt_at = EXCLUDED.next_attempt_at`,
		id, kind, now, after.PatientID)
	if err != nil || tag.RowsAffected() == 0 || kind == pushCanceled {
		return err
	}
	// Who hears of a visit this evening needs no reminder of it this evening.
	if from, to, ok := reminderDay(now); ok && !after.ScheduledAt.Time.Before(from) && after.ScheduledAt.Time.Before(to) {
		_, err = tx.Exec(ctx, `INSERT INTO appointment_reminders (appointment_id, day) VALUES ($1, $2) ON CONFLICT DO NOTHING`, id, sqlDay(from))
	}
	return err
}

// reminderDay is the day whose appointments patients are reminded of at now, if it is the time.
func reminderDay(now time.Time) (from, to time.Time, ok bool) {
	hour := now.In(tehran).Hour()
	from = tehranMidnight(now).AddDate(0, 0, 1)
	return from, from.AddDate(0, 0, 1), hour >= reminderHour && hour < reminderEndHour
}

// sqlDay is the date of a day that starts at midnight in Iran.
func sqlDay(midnight time.Time) string { return midnight.Format(time.DateOnly) }

// RunPatientPush sends what is due now and every 10 seconds until ctx is done. ready is asked first.
func RunPatientPush(ctx context.Context, d *Deps, ready func() error) {
	ticker := time.NewTicker(pushInterval)
	defer ticker.Stop()
	for {
		if ready() == nil {
			runCtx, cancel := context.WithTimeout(ctx, pushTimeout)
			err := guarded("patient push", func() error { return d.runPatientPush(runCtx) })
			cancel()
			if err != nil && !errors.Is(err, errTaskBusy) && ctx.Err() == nil {
				slog.Error("patient push failed", "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (d *Deps) runPatientPush(ctx context.Context) error {
	return d.alone(ctx, "patient_push", func() error {
		now := d.Now()
		if _, err := d.DB.Exec(ctx, `DELETE FROM patient_push_subscriptions WHERE confirmed_at < $1`, now.Add(-pushSubscriptionTTL)); err != nil {
			return err
		}
		if _, err := d.DB.Exec(ctx, `DELETE FROM patient_push_messages WHERE created_at < $1`, now.Add(-pushMaxAge)); err != nil {
			return err
		}
		if err := d.queueReminders(ctx, now); err != nil {
			return err
		}
		for {
			sent, err := d.sendPushMessages(ctx, now)
			if err != nil || sent < pushBatch {
				return err
			}
		}
	})
}

// queueReminders queues the reminders of tomorrow's appointments, each once.
func (d *Deps) queueReminders(ctx context.Context, now time.Time) error {
	from, to, ok := reminderDay(now)
	if !ok {
		return nil
	}
	if _, err := d.DB.Exec(ctx, `DELETE FROM appointment_reminders WHERE day < $1`, sqlDay(from)); err != nil {
		return err
	}
	_, err := d.DB.Exec(ctx, `
		WITH due AS (
			INSERT INTO appointment_reminders (appointment_id, day)
			SELECT a.id, $3 FROM appointments a JOIN patients p ON p.id = a.patient_id
			WHERE a.scheduled_at >= $1 AND a.scheduled_at < $2 AND a.deleted_at IS NULL AND a.status = 'scheduled' AND `+hasPushSubscription+`
			ON CONFLICT DO NOTHING RETURNING appointment_id)
		INSERT INTO patient_push_messages (appointment_id, kind, created_at, next_attempt_at)
		SELECT appointment_id, '`+pushReminder+`', $4, $4 FROM due
		-- A message about the appointment is on its way already, and says the time too.
		ON CONFLICT DO NOTHING`, from, to, sqlDay(from), now)
	return err
}

// pushMessage is a queued message with the appointment as it is now.
type pushMessage struct {
	AppointmentID      pgtype.UUID
	Kind               string
	CreatedAt          time.Time
	Attempts           int
	ScheduledAt        time.Time
	DeletedAt          pgtype.Timestamptz
	Status             string
	ClinicName         string
	PatientName, Phone string
}

// pushPayload is what the browser gets; see GetPushKey in patient_portal.proto.
type pushPayload struct {
	Kind          string `json:"kind"`
	AppointmentID string `json:"appointmentId"`
	ScheduledAt   string `json:"scheduledAt"`
	ClinicName    string `json:"clinicName"`
	PatientName   string `json:"patientName,omitempty"`
}

// sendPushMessages sends up to pushBatch messages that are due, and returns how many there were.
func (d *Deps) sendPushMessages(ctx context.Context, now time.Time) (int, error) {
	rows, err := d.DB.Query(ctx, `
		SELECT m.appointment_id, m.kind, m.created_at, m.attempts, a.scheduled_at, a.deleted_at, a.status, c.name, p.first_name, p.phone
		FROM patient_push_messages m
		JOIN appointments a ON a.id = m.appointment_id
		JOIN clinics c ON c.id = a.clinic_id
		JOIN patients p ON p.id = a.patient_id
		WHERE m.next_attempt_at <= $1 ORDER BY m.next_attempt_at, m.appointment_id LIMIT $2`, now, pushBatch)
	if err != nil {
		return 0, err
	}
	messages, err := pgx.CollectRows(rows, pgx.RowToStructByPos[pushMessage])
	if err != nil {
		return 0, err
	}

	var wg sync.WaitGroup
	slots := make(chan struct{}, pushParallel)
	errs := make([]error, len(messages))
	for i, m := range messages {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			errs[i] = guarded("patient push: message", func() error { return d.sendPushMessage(ctx, m, now) })
		})
	}
	wg.Wait()
	return len(messages), errors.Join(errs...)
}

// sendPushMessage sends a message to every browser of the patient's number. If no browser got
// it and one may still, it stays for later.
func (d *Deps) sendPushMessage(ctx context.Context, m pushMessage, now time.Time) error {
	later, err := d.deliverPush(ctx, m, now)
	if err != nil {
		return err
	}
	// A newer change may have replaced the message meanwhile: that one stays as it is.
	const same = ` WHERE appointment_id = $1 AND kind = $2 AND created_at = $3`
	if later && m.Attempts < len(pushRetries) {
		_, err = d.DB.Exec(ctx, `UPDATE patient_push_messages SET attempts = attempts + 1, next_attempt_at = $4`+same,
			m.AppointmentID, m.Kind, m.CreatedAt, now.Add(pushRetries[m.Attempts]))
	} else {
		_, err = d.DB.Exec(ctx, `DELETE FROM patient_push_messages`+same, m.AppointmentID, m.Kind, m.CreatedAt)
	}
	return err
}

// deliverPush returns whether to try again later.
func (d *Deps) deliverPush(ctx context.Context, m pushMessage, now time.Time) (later bool, err error) {
	mobile, ok := portalMobile(m.Phone)
	// Not true any more: the visit is over, or was canceled or restored since.
	if !ok || !m.ScheduledAt.After(now) || m.DeletedAt.Valid != (m.Kind == pushCanceled) ||
		m.Status != appointmentStatusNames[dentalv1.AppointmentStatus_APPOINTMENT_STATUS_SCHEDULED] {
		return false, nil
	}
	type browser struct {
		ID           pgtype.UUID
		Endpoint     string
		P256DH, Auth []byte
	}
	rows, err := d.DB.Query(ctx, `SELECT id, endpoint, p256dh, auth FROM patient_push_subscriptions WHERE mobile = $1`, mobile)
	if err != nil {
		return false, err
	}
	browsers, err := pgx.CollectRows(rows, pgx.RowToStructByPos[browser])
	if err != nil || len(browsers) == 0 {
		return false, err
	}
	var shared bool
	if err := d.DB.QueryRow(ctx, `SELECT count(*) > 1 FROM patients WHERE phone = ANY($1)`, mobileSpellings(mobile)).Scan(&shared); err != nil {
		return false, err
	}
	payload := pushPayload{
		Kind: m.Kind, AppointmentID: base64.StdEncoding.EncodeToString(uuidBytes(m.AppointmentID)),
		ScheduledAt: m.ScheduledAt.UTC().Format(time.RFC3339), ClinicName: m.ClinicName,
	}
	if shared {
		payload.PatientName = m.PatientName
	}
	message, err := json.Marshal(payload)
	if err != nil {
		return false, err
	}

	var sent bool
	for _, b := range browsers {
		err := d.PatientPush.Send(ctx, webpush.Subscription{Endpoint: b.Endpoint, P256DH: b.P256DH, Auth: b.Auth}, message,
			min(m.ScheduledAt.Sub(now), pushMaxTTL))
		switch {
		case err == nil:
			sent = true
		case errors.Is(err, webpush.ErrGone):
			if _, err := d.DB.Exec(ctx, `DELETE FROM patient_push_subscriptions WHERE id = $1`, b.ID); err != nil {
				return false, fmt.Errorf("forget a browser: %w", err)
			}
		default:
			later = later || errors.Is(err, webpush.ErrTemporary)
			slog.Warn("push message not sent", "error", err)
		}
	}
	return later && !sent, nil
}

// portalMobile is the Iranian mobile number, as 09xxxxxxxxx, that Patient.phone holds in one of
// mobileSpellings.
func portalMobile(phone string) (string, bool) {
	if len(phone) < 10 {
		return "", false
	}
	mobile := "0" + phone[len(phone)-10:]
	return mobile, mobile[1] == '9' && slices.Contains(mobileSpellings(mobile), phone)
}
