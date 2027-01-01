package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/gen/dental/v1/dentalv1connect"
)

const testLoginCode = "123456"

// portal returns a PatientPortalService client that sends the given session token, if any.
func (e *testEnv) portal(token string) dentalv1connect.PatientPortalServiceClient {
	return dentalv1connect.NewPatientPortalServiceClient(e.server.Client(), e.server.URL,
		connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
			return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
				if token != "" {
					req.Header().Add("Cookie", (&http.Cookie{Name: patientTokenCookie, Value: token}).String())
				}
				return next(ctx, req)
			}
		})))
}

// portalLogin logs a mobile number in and returns the session cookie as the server set it.
func (e *testEnv) portalLogin(mobile string) *http.Cookie {
	e.t.Helper()
	ctx, call := connect.NewClientContext(context.Background())
	if _, err := e.portal("").Login(ctx, &dentalv1.PatientPortalServiceLoginRequest{Mobile: mobile, Code: testLoginCode}); err != nil {
		e.t.Fatal(err)
	}
	return responseCookie(e.t, call.ResponseHeader(), patientTokenCookie)
}

// portalNames is the first names of the patients a session shows.
func (e *testEnv) portalNames(token string) []string {
	e.t.Helper()
	res, err := e.portal(token).GetProfile(context.Background(), &dentalv1.PatientPortalServiceGetProfileRequest{})
	if err != nil {
		e.t.Fatal(err)
	}
	var names []string
	for _, p := range res.GetPatients() {
		names = append(names, p.GetFirstName())
	}
	return names
}

func TestPatientPortal(t *testing.T) {
	e := newTestEnv(t)
	e.deps.PatientLoginTestCode = testLoginCode
	ctx := context.Background()
	now := time.Now()
	clinicToken := e.clinicToken(1, "alice")
	alice := e.sync(clinicToken)

	// A family with one number, entered in every spelling, and somebody else.
	var patients []*dentalv1.Patient
	for i, p := range []struct{ name, phone string }{
		{"A", "09121234567"}, {"B", "+989121234567"}, {"C", "989121234567"}, {"D", "00989121234567"}, {"E", "9121234567"},
		{"Other", "09121234568"}, {"None", ""},
	} {
		patient := testPatient(personCode(8000+i), p.name, now.Add(-time.Hour))
		patient.Phone = p.phone
		patients = append(patients, patient)
	}
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{Patients: patients}); err != nil {
		t.Fatal(err)
	}

	if _, err := e.portal("").RequestLoginCode(ctx, &dentalv1.RequestLoginCodeRequest{Mobile: "09121234567"}); err != nil {
		t.Fatal(err)
	}
	cookie := e.portalLogin("09121234567")
	if !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode ||
		cookie.Path != "/dental.v1.PatientPortalService/" || cookie.MaxAge != int(patientSessionTTL/time.Second) {
		t.Fatalf("cookie = %v", cookie)
	}
	if got := e.portalNames(cookie.Value); len(got) != 5 || got[0] != "A" || got[4] != "E" {
		t.Fatalf("patients = %v", got)
	}

	// A number that is changed on a patient stops showing them at once.
	patients[0].Phone = "09121234569"
	patients[0].UpdatedAt = testPatient("", "", now).GetUpdatedAt()
	if _, err := alice.Push(ctx, &dentalv1.PushRequest{Patients: patients[:1]}); err != nil {
		t.Fatal(err)
	}
	if got := e.portalNames(cookie.Value); len(got) != 4 {
		t.Fatalf("patients after the change = %v", got)
	}

	// A number no patient has logs in too, and sees nobody: nothing tells it apart before.
	if got := e.portalNames(e.portalLogin("09350000000").Value); len(got) != 0 {
		t.Fatalf("patients of an unknown number = %v", got)
	}

	// Sessions of the portal and of the apps do not work for each other.
	getProfile := func(token string) error {
		_, err := e.portal(token).GetProfile(ctx, &dentalv1.PatientPortalServiceGetProfileRequest{})
		return err
	}
	wantCode(t, getProfile(""), connect.CodeUnauthenticated, reasonUnauthenticated)
	wantCode(t, getProfile(clinicToken), connect.CodeUnauthenticated, reasonUnauthenticated)
	_, err := e.sync(cookie.Value).Pull(ctx, &dentalv1.PullRequest{})
	wantCode(t, err, connect.CodeUnauthenticated, reasonUnauthenticated)

	// A session ends on logout, and by itself.
	other := e.portalLogin("09121234567")
	if _, err := e.portal(cookie.Value).Logout(ctx, &dentalv1.PatientPortalServiceLogoutRequest{}); err != nil {
		t.Fatal(err)
	}
	wantCode(t, getProfile(cookie.Value), connect.CodeUnauthenticated, reasonUnauthenticated)
	if err := getProfile(other.Value); err != nil {
		t.Fatalf("another session of the number: %v", err)
	}
	e.deps.Now = func() time.Time { return now.Add(patientSessionTTL + time.Minute) }
	wantCode(t, getProfile(other.Value), connect.CodeUnauthenticated, reasonUnauthenticated)
}

func TestPatientPortalLoginRefused(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	login := func(mobile, code string) error {
		_, err := e.portal("").Login(ctx, &dentalv1.PatientPortalServiceLoginRequest{Mobile: mobile, Code: code})
		return err
	}

	// Without the test code nobody can log in: no code can be sent.
	_, err := e.portal("").RequestLoginCode(ctx, &dentalv1.RequestLoginCodeRequest{Mobile: "09121234567"})
	wantCode(t, err, connect.CodeFailedPrecondition, reasonSMSUnavailable)
	wantCode(t, login("09121234567", testLoginCode), connect.CodeFailedPrecondition, reasonSMSUnavailable)

	e.deps.PatientLoginTestCode = testLoginCode
	for _, mobile := range []string{"", "9121234567", "+989121234567", "02188776655", "0912123456", "091212345678", "۰۹۱۲۱۲۳۴۵۶۷"} {
		wantCode(t, login(mobile, testLoginCode), connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	for _, code := range []string{"", "12345", "1234567", "12345a"} {
		wantCode(t, login("09121234567", code), connect.CodeInvalidArgument, reasonInvalidArgument)
	}

	// After too many wrong codes the right one does not work either, for this number only.
	for range e.deps.Attempts.PerAccount {
		wantCode(t, login("09121234567", "000000"), connect.CodeUnauthenticated, reasonInvalidLoginCode)
	}
	wantCode(t, login("09121234567", testLoginCode), connect.CodeResourceExhausted, reasonTooManyAttempts)
	if err := login("09121234568", testLoginCode); err != nil {
		t.Fatalf("another number: %v", err)
	}
	if n := e.count(`patient_sessions`); n != 1 {
		t.Fatalf("%d sessions, want 1", n)
	}
}
