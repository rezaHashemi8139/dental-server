package service

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"connectrpc.com/connect"

	dentalv1 "dental-server/gen/dental/v1"
)

func TestPublicClinics(t *testing.T) {
	e := newTestEnv(t)
	get := func(notReady error) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		PublicClinicsHandler(e.deps.DB, func() error { return notReady }).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/public/clinics", nil))
		return w
	}
	list := func() []map[string]any {
		t.Helper()
		w := get(nil)
		var res struct {
			Clinics []map[string]any `json:"clinics"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("%d %s: %v", w.Code, w.Body, err)
		}
		return res.Clinics
	}

	// Without clinics the list is empty, not null.
	if got := list(); got == nil || len(got) != 0 {
		t.Fatalf("clinics = %v", got)
	}

	// A clinic is listed once its owner agreed, not before.
	setListed := func(token string, listed bool) {
		t.Helper()
		if _, err := e.installationWith(token).SetWebsiteListing(context.Background(), &dentalv1.SetWebsiteListingRequest{Listed: listed}); err != nil {
			t.Fatal(err)
		}
		res, err := e.installationWith(token).GetWebsiteListing(context.Background(), &dentalv1.GetWebsiteListingRequest{})
		if err != nil || res.GetListed() != listed {
			t.Fatalf("listing = %v, %v, want %v", res, err, listed)
		}
	}
	bob, alice := e.clinicToken(1, "bob"), e.clinicToken(2, "alice")
	if got := list(); len(got) != 0 {
		t.Fatalf("clinics without consent = %v", got)
	}
	setListed(bob, true)
	if got := list(); len(got) != 1 || got[0]["name"] != "Clinic bob" {
		t.Fatalf("clinics = %v", got)
	}
	setListed(alice, true)
	if _, err := e.deps.DB.Exec(context.Background(), `UPDATE clinics SET latitude = NULL, longitude = NULL WHERE name = 'Clinic bob'`); err != nil {
		t.Fatal(err)
	}
	clinics := list()
	if len(clinics) != 2 || clinics[0]["name"] != "Clinic alice" || clinics[1]["name"] != "Clinic bob" {
		t.Fatalf("clinics = %v", clinics)
	}
	// Exactly these fields are public. A new one needs a decision, not only a column.
	public := []string{"address", "city", "id", "latitude", "longitude", "name", "owner", "phone", "province"}
	if got := slices.Sorted(maps.Keys(clinics[0])); !slices.Equal(got, public) {
		t.Errorf("fields = %v, want %v", got, public)
	}
	if clinics[0]["owner"] != "Dr. alice" {
		t.Errorf("owner = %v", clinics[0]["owner"])
	}
	for field, value := range clinics[0] {
		if value == "" || value == nil {
			t.Errorf("%s is empty", field)
		}
	}
	if _, ok := clinics[1]["latitude"]; ok {
		t.Errorf("a clinic without a location = %v", clinics[1])
	}

	// The consent is on record with the owner's name; withdrawing it takes the clinic off.
	if n := e.count(`clinics c WHERE c.website_listed_at IS NOT NULL AND c.website_listed_by = c.owner_id`); n != 2 {
		t.Errorf("%d consents on record, want 2", n)
	}
	setListed(bob, false)
	if got := list(); len(got) != 1 || got[0]["name"] != "Clinic alice" {
		t.Fatalf("clinics after withdrawing = %v", got)
	}

	if w := get(errors.New("migrations pending")); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("database not ready: %d %s", w.Code, w.Body)
	}
}

// Only the owner decides, also without a subscription; another admin of the clinic does not.
func TestWebsiteListingOwnerOnly(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	inst := e.register(1, "alice")
	res, err := e.rawLogin(inst, "alice", "Passw0rd-alice")
	if err != nil || !res.GetBillingOnly() {
		t.Fatalf("login without a subscription = %v, %v", res, err)
	}
	owner := e.installationWith(res.GetSessionToken())
	for _, listed := range []bool{true, false} {
		if _, err := owner.SetWebsiteListing(ctx, &dentalv1.SetWebsiteListingRequest{Listed: listed}); err != nil {
			t.Fatal(err)
		}
	}

	e.subscribe("alice", 1, 1, 30)
	login, err := e.login(inst, "alice", "Passw0rd-alice")
	if err != nil {
		t.Fatal(err)
	}
	staff := e.signUp("bob")
	if _, err := e.members(login.res.GetSessionToken()).AddMember(ctx, &dentalv1.AddMemberRequest{UserId: staff.GetId(), IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	staffLogin, err := e.login(inst, "bob", "Passw0rd-bob")
	if err != nil {
		t.Fatal(err)
	}
	admin := e.installationWith(staffLogin.res.GetSessionToken())
	_, err = admin.SetWebsiteListing(ctx, &dentalv1.SetWebsiteListingRequest{Listed: true})
	wantCode(t, err, connect.CodePermissionDenied, reasonNotClinicOwner)
	_, err = admin.GetWebsiteListing(ctx, &dentalv1.GetWebsiteListingRequest{})
	wantCode(t, err, connect.CodePermissionDenied, reasonNotClinicOwner)
	if n := e.count(`clinics WHERE website_listed_at IS NOT NULL`); n != 0 {
		t.Errorf("%d clinics listed, want 0", n)
	}
}
