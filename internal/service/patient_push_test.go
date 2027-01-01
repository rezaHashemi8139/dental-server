package service

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/webpush"
)

// fakePush records what is sent; errs is what the push service answers, by endpoint.
type fakePush struct {
	mu   sync.Mutex
	sent []string
	ttls []time.Duration
	errs map[string]error
}

func (f *fakePush) PublicKey() string { return "public-key" }

func (f *fakePush) Send(_ context.Context, s webpush.Subscription, message []byte, ttl time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	name := s.Endpoint[strings.LastIndex(s.Endpoint, "/")+1:]
	if err := f.errs[name]; err != nil {
		return err
	}
	var m map[string]string
	if err := json.Unmarshal(message, &m); err != nil {
		return err
	}
	f.sent = append(f.sent, strings.TrimSuffix(fmt.Sprintf("%s %s %s %s %s %s", name, m["kind"], m["appointmentId"], m["scheduledAt"], m["clinicName"], m["patientName"]), " "))
	f.ttls = append(f.ttls, ttl)
	return nil
}

// take returns what was sent since the last call, sorted.
func (f *fakePush) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	sent := f.sent
	f.sent, f.ttls = nil, nil
	slices.Sort(sent)
	return sent
}

// pushEnv is a clinic whose clock stands at noon in Iran, and patients with browsers.
type pushEnv struct {
	*testEnv
	push  *fakePush
	now   time.Time
	alice func(req *dentalv1.PushRequest)
}

func newPushEnv(t *testing.T) *pushEnv {
	e := &pushEnv{testEnv: newTestEnv(t), push: &fakePush{errs: map[string]error{}}}
	e.deps.PatientLoginTestCode, e.deps.PatientPush = testLoginCode, e.push
	e.now = tehranMidnight(time.Now()).AddDate(0, 0, 1).Add(12 * time.Hour)
	e.deps.Now = func() time.Time { return e.now }
	clinic := e.sync(e.clinicToken(1, "alice"))
	e.alice = func(req *dentalv1.PushRequest) {
		t.Helper()
		if res, err := clinic.Push(context.Background(), req); err != nil || len(res.GetRejected()) != 0 {
			t.Fatalf("push: %v, %v", res, err)
		}
	}
	return e
}

func (e *pushEnv) appointment(a *dentalv1.Appointment) {
	e.t.Helper()
	e.alice(&dentalv1.PushRequest{Appointments: []*dentalv1.Appointment{a}})
}

func pushSubscription(t *testing.T, name string) *dentalv1.PatientPortalServiceSavePushSubscriptionRequest {
	t.Helper()
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &dentalv1.PatientPortalServiceSavePushSubscriptionRequest{
		Endpoint: "https://fcm.googleapis.com/fcm/send/" + name, P256Dh: key.PublicKey().Bytes(), Auth: make([]byte, 16),
	}
}

func (e *pushEnv) subscribe(token, name string) {
	e.t.Helper()
	if _, err := e.portal(token).SavePushSubscription(context.Background(), pushSubscription(e.t, name)); err != nil {
		e.t.Fatal(err)
	}
}

// wantSent runs the worker once and compares what it sends.
func (e *pushEnv) wantSent(want ...string) {
	e.t.Helper()
	if err := e.deps.runPatientPush(context.Background()); err != nil {
		e.t.Fatal(err)
	}
	slices.Sort(want)
	if got := e.push.take(); !slices.Equal(got, want) {
		e.t.Fatalf("sent %q, want %q", got, want)
	}
}

func pushText(browser, kind string, a *dentalv1.Appointment, rest string) string {
	return fmt.Sprintf("%s %s %s %s %s", browser, kind, base64.StdEncoding.EncodeToString(a.GetId()), a.GetScheduledAt().AsTime().Format(time.RFC3339), rest)
}

func TestPatientPushChanges(t *testing.T) {
	e := newPushEnv(t)
	sara := testPatient(personCode(8500), "Sara", e.now.Add(-time.Hour))
	sara.Phone = "+989121234567"
	other := testPatient(personCode(8501), "Other", e.now.Add(-time.Hour))
	other.Phone = "09121234568"
	e.alice(&dentalv1.PushRequest{Patients: []*dentalv1.Patient{sara, other}})
	e.subscribe(e.portalLogin("09121234567").Value, "phone")
	e.subscribe(e.portalLogin("09121234567").Value, "laptop")
	visit := e.now.Add(72 * time.Hour)
	// change is the appointment as the clinic changes it now.
	change := func(id byte, at time.Time) *dentalv1.Appointment {
		e.now = e.now.Add(time.Second)
		return testAppointment(id, sara, at, e.now)
	}

	// Booked: to every browser of the number, once. Nobody has the other patient's number.
	a := change(1, visit)
	e.appointment(a)
	e.appointment(testAppointment(2, other, visit, e.now))
	if n := e.count(`patient_push_messages`); n != 1 {
		t.Fatalf("%d messages queued, want 1", n)
	}
	if err := e.deps.runPatientPush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(e.push.ttls) != 2 || e.push.ttls[0] != pushMaxTTL {
		t.Errorf("ttl = %v", e.push.ttls)
	}
	if got, want := e.push.take(), []string{pushText("laptop", "booked", a, "Clinic alice"), pushText("phone", "booked", a, "Clinic alice")}; !slices.Equal(got, want) {
		t.Fatalf("sent %q, want %q", got, want)
	}
	e.wantSent()

	// Another field, or the same change again, is no news; another time and the end are.
	a = change(1, visit)
	a.DoctorId = e.userID("alice")
	e.appointment(a)
	e.appointment(a)
	e.wantSent()
	a = change(1, visit.Add(time.Hour))
	e.appointment(a)
	e.wantSent(pushText("laptop", "moved", a, "Clinic alice"), pushText("phone", "moved", a, "Clinic alice"))
	a = change(1, visit.Add(time.Hour))
	a.DeletedAt = timestamppb.New(e.now)
	e.appointment(a)
	e.wantSent(pushText("laptop", "canceled", a, "Clinic alice"), pushText("phone", "canceled", a, "Clinic alice"))

	// Before the patient heard of it: a booking that moves is still a booking, and one that is
	// canceled is nothing.
	e.appointment(change(3, visit))
	a = change(3, visit.Add(time.Hour))
	e.appointment(a)
	e.appointment(change(4, visit))
	gone := change(4, visit)
	gone.DeletedAt = timestamppb.New(e.now)
	e.appointment(gone)
	e.wantSent(pushText("laptop", "booked", a, "Clinic alice"), pushText("phone", "booked", a, "Clinic alice"))

	// Nothing about the past, about visits that are done, or about what was changed long ago.
	e.appointment(change(5, e.now.Add(-time.Hour)))
	done := change(6, visit)
	done.Status = dentalv1.AppointmentStatus_APPOINTMENT_STATUS_DONE
	e.appointment(done)
	e.appointment(testAppointment(7, sara, visit, e.now.Add(-pushMaxAge-time.Minute)))
	if n := e.count(`patient_push_messages`); n != 0 {
		t.Errorf("%d messages queued, want 0", n)
	}

	// With the same number for two patients, the message says whose visit it is.
	other.Phone, other.UpdatedAt = "9121234567", timestamppb.New(e.now)
	e.alice(&dentalv1.PushRequest{Patients: []*dentalv1.Patient{other}})
	a = change(8, visit)
	e.appointment(a)
	// The message goes to the number the patient has when it is sent.
	e.wantSent(pushText("laptop", "booked", a, "Clinic alice Sara"), pushText("phone", "booked", a, "Clinic alice Sara"))
	e.appointment(change(8, visit.Add(time.Hour)))
	sara.Phone, sara.UpdatedAt = "09121234569", timestamppb.New(e.now)
	e.alice(&dentalv1.PushRequest{Patients: []*dentalv1.Patient{sara}})
	e.wantSent()
	if n := e.count(`patient_push_messages`); n != 0 {
		t.Errorf("%d messages left, want 0", n)
	}
}

func TestPatientPushReminders(t *testing.T) {
	e := newPushEnv(t)
	sara := testPatient(personCode(8510), "Sara", e.now.Add(-time.Hour))
	sara.Phone = "09121234567"
	e.alice(&dentalv1.PushRequest{Patients: []*dentalv1.Patient{sara}})
	tomorrow := tehranMidnight(e.now).AddDate(0, 0, 1)
	first, last := testAppointment(1, sara, tomorrow, e.now), testAppointment(2, sara, tomorrow.Add(24*time.Hour-time.Minute), e.now)
	canceled := testAppointment(3, sara, tomorrow.Add(time.Hour), e.now)
	canceled.DeletedAt = timestamppb.New(e.now)
	// Booked before the patient allowed notifications: no message about that.
	e.alice(&dentalv1.PushRequest{Appointments: []*dentalv1.Appointment{first, last, canceled,
		testAppointment(4, sara, tomorrow.Add(-time.Minute), e.now), testAppointment(5, sara, tomorrow.Add(24*time.Hour), e.now)}})
	e.subscribe(e.portalLogin("09121234567").Value, "phone")

	e.now = tehranMidnight(e.now).Add(reminderHour*time.Hour - time.Second)
	e.wantSent()
	e.now = e.now.Add(time.Second)
	e.wantSent(pushText("phone", "reminder", first, "Clinic alice"), pushText("phone", "reminder", last, "Clinic alice"))
	e.now = e.now.Add(time.Minute)
	e.wantSent()

	// Who hears of a visit this evening is not reminded of it as well.
	late := testAppointment(6, sara, tomorrow.Add(10*time.Hour), e.now)
	e.appointment(late)
	e.wantSent(pushText("phone", "booked", late, "Clinic alice"))
	e.now = e.now.Add(time.Minute)
	e.wantSent()

	// Not in the night, and the next day is a new one.
	e.now = tehranMidnight(e.now).Add(reminderEndHour * time.Hour)
	if _, err := e.deps.DB.Exec(context.Background(), `DELETE FROM appointment_reminders`); err != nil {
		t.Fatal(err)
	}
	e.wantSent()
	e.now = tomorrow.Add(reminderHour * time.Hour)
	next := testAppointment(5, sara, tomorrow.Add(24*time.Hour), e.now)
	e.wantSent(pushText("phone", "reminder", next, "Clinic alice"))
}

func TestPatientPushDelivery(t *testing.T) {
	e := newPushEnv(t)
	sara := testPatient(personCode(8520), "Sara", e.now.Add(-time.Hour))
	sara.Phone = "09121234567"
	e.alice(&dentalv1.PushRequest{Patients: []*dentalv1.Patient{sara}})
	token := e.portalLogin("09121234567").Value
	e.subscribe(token, "phone")
	visit := e.now.Add(72 * time.Hour)

	// The push service cannot be reached: again after each of pushRetries, then never.
	e.push.errs["phone"] = fmt.Errorf("%w: no connection", webpush.ErrTemporary)
	a := testAppointment(1, sara, visit, e.now)
	e.appointment(a)
	e.wantSent()
	if n := e.count(`patient_push_messages WHERE attempts = 1`); n != 1 {
		t.Fatal("the message is not kept for later")
	}
	delete(e.push.errs, "phone")
	e.wantSent()
	e.now = e.now.Add(pushRetries[0])
	e.wantSent(pushText("phone", "booked", a, "Clinic alice"))

	e.push.errs["phone"] = webpush.ErrTemporary
	e.appointment(testAppointment(2, sara, visit, e.now))
	for _, wait := range append([]time.Duration{0}, pushRetries...) {
		e.now = e.now.Add(wait)
		e.wantSent()
	}
	if n := e.count(`patient_push_messages`); n != 0 {
		t.Error("the message is kept after the last attempt")
	}

	// Once one browser got it, it is not sent again for the other.
	e.subscribe(token, "laptop")
	a = testAppointment(3, sara, visit, e.now)
	e.appointment(a)
	e.wantSent(pushText("laptop", "booked", a, "Clinic alice"))
	if n := e.count(`patient_push_messages`); n != 0 {
		t.Error("the message is kept although a browser got it")
	}

	// A browser that is gone is forgotten; any other refusal drops only the message.
	e.push.errs["phone"], e.push.errs["laptop"] = webpush.ErrGone, fmt.Errorf("refused")
	e.appointment(testAppointment(4, sara, visit, e.now))
	e.wantSent()
	if e.count(`patient_push_messages`) != 0 || e.count(`patient_push_subscriptions WHERE endpoint LIKE '%/phone'`) != 0 ||
		e.count(`patient_push_subscriptions WHERE endpoint LIKE '%/laptop'`) != 1 {
		t.Error("the message or the wrong browser is kept")
	}

	// A message that waited too long, e.g. while the server was down, is not sent.
	clear(e.push.errs)
	e.appointment(testAppointment(5, sara, visit, e.now))
	e.now = e.now.Add(pushMaxAge + time.Second)
	e.wantSent()

	// Nor anything to a browser in which the portal was not opened for long.
	e.now = e.now.Add(pushSubscriptionTTL)
	e.wantSent()
	if n := e.count(`patient_push_subscriptions`); n != 0 {
		t.Errorf("%d browsers kept, want 0", n)
	}
}

func TestPatientPushSubscriptions(t *testing.T) {
	e := newPushEnv(t)
	ctx := context.Background()
	type saveRequest = dentalv1.PatientPortalServiceSavePushSubscriptionRequest
	save := func(token string, req *saveRequest) error {
		_, err := e.portal(token).SavePushSubscription(ctx, req)
		return err
	}
	remove := func(token, name string) error {
		_, err := e.portal(token).DeletePushSubscription(ctx,
			&dentalv1.PatientPortalServiceDeletePushSubscriptionRequest{Endpoint: "https://fcm.googleapis.com/fcm/send/" + name})
		return err
	}
	registered := func(name, mobile string) bool {
		t.Helper()
		return e.count(`patient_push_subscriptions WHERE endpoint LIKE '%/' || $1 AND mobile = $2`, name, mobile) == 1
	}
	token, other := e.portalLogin("09121234567").Value, e.portalLogin("09121234568").Value

	key, err := e.portal(token).GetPushKey(ctx, &dentalv1.PatientPortalServiceGetPushKeyRequest{})
	if err != nil || key.GetPublicKey() != "public-key" {
		t.Errorf("key = %v, %v", key, err)
	}

	// A browser belongs to the number that is logged in with there last, and only that number
	// can remove it.
	e.subscribe(token, "phone")
	e.subscribe(other, "phone")
	if registered("phone", "09121234567") || !registered("phone", "09121234568") {
		t.Error("the browser did not move to the other number")
	}
	if err := remove(token, "phone"); err != nil || !registered("phone", "09121234568") {
		t.Errorf("removed by another number: %v", err)
	}
	for range 2 {
		if err := remove(other, "phone"); err != nil || registered("phone", "09121234568") {
			t.Errorf("remove: %v", err)
		}
	}

	// At most maxPushSubscriptions for one number: the one confirmed longest ago makes room.
	for i := range maxPushSubscriptions {
		e.now = e.now.Add(time.Second)
		e.subscribe(token, fmt.Sprintf("b%d", i))
	}
	e.now = e.now.Add(time.Second)
	e.subscribe(token, "b0")
	e.subscribe(token, "new")
	if e.count(`patient_push_subscriptions`) != maxPushSubscriptions || registered("b1", "09121234567") || !registered("b0", "09121234567") {
		t.Error("the wrong browser made room")
	}

	// Logout removes the browsers of that session only.
	again := e.portalLogin("09121234567").Value
	e.subscribe(again, "again")
	if _, err := e.portal(token).Logout(ctx, &dentalv1.PatientPortalServiceLogoutRequest{}); err != nil {
		t.Fatal(err)
	}
	if e.count(`patient_push_subscriptions`) != 1 || !registered("again", "09121234567") {
		t.Error("logout removed the wrong browsers")
	}

	for name, change := range map[string]func(*saveRequest){
		"no endpoint": func(r *saveRequest) { r.Endpoint = "" }, "another server": func(r *saveRequest) { r.Endpoint = "https://localhost/a" },
		"short key": func(r *saveRequest) { r.P256Dh = r.P256Dh[:64] }, "no point": func(r *saveRequest) { r.P256Dh = make([]byte, 65) },
		"short secret": func(r *saveRequest) { r.Auth = nil },
	} {
		t.Log(name)
		req := pushSubscription(t, "bad")
		change(req)
		wantCode(t, save(again, req), connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	wantCode(t, save("", pushSubscription(t, "bad")), connect.CodeUnauthenticated, reasonUnauthenticated)
	wantCode(t, save(token, pushSubscription(t, "bad")), connect.CodeUnauthenticated, reasonUnauthenticated)

	// Without a key there are no notifications.
	e.deps.PatientPush = nil
	_, err = e.portal(again).GetPushKey(ctx, &dentalv1.PatientPortalServiceGetPushKeyRequest{})
	wantCode(t, err, connect.CodeFailedPrecondition, reasonPushUnavailable)
	wantCode(t, save(again, pushSubscription(t, "bad")), connect.CodeFailedPrecondition, reasonPushUnavailable)
	if err := remove(again, "again"); err != nil || registered("again", "09121234567") {
		t.Errorf("remove without a key: %v", err)
	}
}

func TestPortalMobile(t *testing.T) {
	for _, phone := range mobileSpellings("09121234567") {
		if mobile, ok := portalMobile(phone); !ok || mobile != "09121234567" {
			t.Errorf("%s = %q, %v", phone, mobile, ok)
		}
	}
	for _, phone := range []string{"", "912123456", "02112345678", "+449121234567", "1" + "9121234567"} {
		if mobile, ok := portalMobile(phone); ok {
			t.Errorf("%s = %q", phone, mobile)
		}
	}
}
