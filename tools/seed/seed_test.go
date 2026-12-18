package main

import (
	"bytes"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"buf.build/go/protovalidate"

	dentalv1 "dental-server/gen/dental/v1"
)

const testLicense = "QA-TEST-001"

// The same value as dental-server's TestPatientID and the desktop app's
// patient_id_matches_the_server: every side must derive the same id.
func TestPatientIDMatchesTheServer(t *testing.T) {
	if got := hex.EncodeToString(patientID("0012345679")); got != "3cc05a27428a8621a9efab0ad5d2b80a" {
		t.Fatalf("patientID = %s", got)
	}
}

func TestIranianCheckDigit(t *testing.T) {
	// 0012345679 is a well-formed code (used as the example in patient.proto).
	if got := iranianCheckDigit([]int{0, 0, 1, 2, 3, 4, 5, 6, 7}); got != 9 {
		t.Fatalf("check digit = %d, want 9", got)
	}
	if !isValidNationalCode("0012345679") || isValidNationalCode("0012345678") {
		t.Fatal("isValidNationalCode disagrees with the known example")
	}
}

// Every identity code the seed sends is invented and can never be a real person's
// (SEC-F-012, SEC-F-013): national-style codes fail the check digit, other codes and
// medical council codes carry a fake prefix.
func TestGeneratedCodesAreClearlyFake(t *testing.T) {
	s, planned := testPlan(t, time.Now())
	codes := 0
	for _, a := range s.ds.Accounts {
		code := s.accountIdentity(a.Key).GetNumber()
		if len(code) != 10 || isValidNationalCode(code) {
			t.Errorf("account %s: code %q is a valid national ID", a.Key, code)
		}
		codes++
		if a.IsDoctor && !strings.HasPrefix(medicalCode(s.license, a.Key), fakeMedicalCodePrefix) {
			t.Errorf("account %s: medical code %q has no fake prefix", a.Key, medicalCode(s.license, a.Key))
		}
	}
	for _, p := range planned.patients {
		code := p.GetIdentity().GetNumber()
		switch {
		case strings.HasPrefix(code, fakePassportPrefix):
		case len(code) == 10 && !isValidNationalCode(code):
		default:
			t.Errorf("patient %s %s: code %q is neither an invalid national ID nor fake-prefixed", p.GetFirstName(), p.GetLastName(), code)
		}
		codes++
	}
	if codes != len(s.ds.Accounts)+len(planned.patients) || codes < 48 {
		t.Errorf("checked %d codes", codes)
	}
	// Many keys, not only the dataset's: the wrong check digit never lands on the right one.
	for i := range 10_000 {
		if code := nationalCode(testLicense, strconv.Itoa(i)); isValidNationalCode(code) {
			t.Fatalf("generated code %q is a valid national ID", code)
		}
	}
}

// Mobile numbers have 12 digits: no Iranian mobile number does (SEC-F-014).
func TestMobileNumbersCannotExist(t *testing.T) {
	ds, err := loadDataset("")
	if err != nil {
		t.Fatal(err)
	}
	phones := []string{}
	for _, a := range ds.Accounts {
		phones = append(phones, a.Phone)
	}
	for _, p := range ds.Patients {
		phones = append(phones, p.Phone)
	}
	for _, phone := range phones {
		if strings.HasPrefix(phone, "09") && len(phone) != 12 {
			t.Errorf("mobile %q could be a real Iranian number", phone)
		}
	}
}

func TestDerivedValuesAreStablePerLicense(t *testing.T) {
	if nationalCode(testLicense, "x") != nationalCode(strings.ToLower(testLicense), "x") {
		t.Error("codes depend on the license's case, which the server ignores")
	}
	if nationalCode(testLicense, "x") == nationalCode("QA-TEST-002", "x") {
		t.Error("two clinics get the same codes")
	}
	if !bytes.Equal(stableID(testLicense, "treatment", "P01/0"), stableID(testLicense, "treatment", "P01/0")) {
		t.Error("ids change between runs")
	}
	if got := accountUsername("qa/seed.1", "accountant"); got != "qa-seed.1.accountant" {
		t.Errorf("username = %q", got)
	}
	if code := passportCode(testLicense, "patient/P09"); len(code) != len(fakePassportPrefix)+8 || !strings.HasPrefix(code, fakePassportPrefix) {
		t.Errorf("passport code = %q", code)
	}
}

func testPlan(t *testing.T, now time.Time) (*seeder, *records) {
	t.Helper()
	ds, err := loadDataset("")
	if err != nil {
		t.Fatal(err)
	}
	s := &seeder{ds: ds, license: testLicense, appVersion: defaultAppVersion, now: now, people: people{}}
	planned, messages := s.placeholderPlan(1)
	for _, m := range messages {
		if err := protovalidate.Validate(m); err != nil {
			t.Fatalf("%T breaks a server rule: %v", m, err)
		}
	}
	return s, planned
}

// Every request the seed would send passes the server's validation rules, and the
// dataset holds the special cases the test plans rely on (seed-data.md).
func TestDatasetCoversTheSpecialCases(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	_, planned := testPlan(t, now)
	t.Logf("%d patients, %d alerts (%d versions), %d treatments, %d appointments",
		len(planned.patients), len(planned.alerts), countVersions(planned.alerts), len(planned.treatments), len(planned.appointments))

	if n := len(planned.patients); n < 40 {
		t.Errorf("%d patients, want at least 40", n)
	}
	identities := map[string]bool{}
	bloodTypes := map[dentalv1.BloodType]bool{}
	genders := map[dentalv1.Gender]bool{}
	has80CharEmail := false
	for _, p := range planned.patients {
		if identities[p.GetIdentity().GetNumber()] {
			t.Errorf("identity %s used twice", p.GetIdentity().GetNumber())
		}
		identities[p.GetIdentity().GetNumber()] = true
		bloodTypes[p.GetBloodType()] = true
		genders[p.GetGender()] = true
		has80CharEmail = has80CharEmail || len(p.GetEmail()) == 80
	}
	if len(bloodTypes) != 9 {
		t.Errorf("%d blood types (with unknown), want all 9", len(bloodTypes))
	}
	if len(genders) != 3 {
		t.Errorf("%d genders (with unknown), want all 3", len(genders))
	}
	if !has80CharEmail {
		t.Error("no 80-character email")
	}

	type alertStats struct{ critical, current int }
	byPatient := map[string]*alertStats{}
	kinds := map[string]bool{}
	has2000Details, hasEdited, hasRemoved := false, false, false
	for _, chain := range planned.alerts {
		last := chain.versions[len(chain.versions)-1]
		stats := byPatient[chain.patientKey]
		if stats == nil {
			stats = &alertStats{}
			byPatient[chain.patientKey] = stats
		}
		if !last.GetRemoved() {
			stats.current++
			if last.GetSeverity() == dentalv1.MedicalAlertSeverity_MEDICAL_ALERT_SEVERITY_CRITICAL {
				stats.critical++
			}
		}
		kinds[last.GetCategory().String()+"/"+last.GetSeverity().String()] = true
		has2000Details = has2000Details || utf8.RuneCountInString(last.GetDetails()) == 2000
		hasEdited = hasEdited || (len(chain.versions) == 2 && !last.GetRemoved())
		hasRemoved = hasRemoved || last.GetRemoved()
	}
	if s := byPatient["P04"]; s == nil || s.critical < 5 {
		t.Error("P04 should have 5 or more critical alerts")
	}
	if s := byPatient["P03"]; s == nil || s.current < 8 {
		t.Error("P03 should have 8 or more alerts")
	}
	if len(kinds) != len(alertCategories)*len(alertSeverities) {
		t.Errorf("%d category/severity pairs, want every one", len(kinds))
	}
	if !has2000Details || !hasEdited || !hasRemoved {
		t.Errorf("2000-character details %v, edited alert %v, removed alert %v: want all", has2000Details, hasEdited, hasRemoved)
	}

	p06 := patientID(nationalCode(testLicense, "patient/P06"))
	upcoming, withoutDoctor, cancelled := 0, 0, 0
	for _, a := range planned.appointments {
		if a.GetScheduledAt().AsTime().After(now) && a.GetDeletedAt() == nil && bytes.Equal(a.GetPatientId(), p06) {
			upcoming++
		}
		if len(a.GetDoctorId()) == 0 {
			withoutDoctor++
		}
		if a.GetDeletedAt() != nil {
			cancelled++
		}
		if a.GetUpdatedAt().AsTime().After(now) {
			t.Errorf("appointment %x was booked in the future", a.GetId())
		}
		if a.GetScheduledAt().AsTime().Before(now.Add(-8*day)) || a.GetScheduledAt().AsTime().After(now.Add(61*day)) {
			t.Errorf("appointment %x is outside the past week and the next two months", a.GetId())
		}
	}
	if upcoming < 15 {
		t.Errorf("P06 has %d upcoming appointments, want 15", upcoming)
	}
	if withoutDoctor == 0 || cancelled == 0 {
		t.Errorf("%d appointments without a doctor, %d cancelled: want some of each", withoutDoctor, cancelled)
	}

	deleted, allTeeth := 0, false
	for _, tr := range planned.treatments {
		if tr.GetPerformedAt().AsTime().After(now) || tr.GetPerformedAt().AsTime().Before(now.Add(-treatmentHistoryDays*day)) {
			t.Errorf("treatment %x is outside the past two years", tr.GetId())
		}
		if tr.GetDeletedAt() != nil {
			deleted++
		}
		allTeeth = allTeeth || len(tr.GetTooth()) == 95
	}
	if len(planned.treatments) < 150 || deleted == 0 || !allTeeth {
		t.Errorf("%d treatments, %d deleted, all 32 teeth %v", len(planned.treatments), deleted, allTeeth)
	}
}

// A later run (another day) builds the same ids, so it finds what exists.
func TestIdsDoNotDependOnTheRunDate(t *testing.T) {
	_, first := testPlan(t, time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC))
	_, later := testPlan(t, time.Date(2027, 2, 1, 16, 0, 0, 0, time.UTC))
	ids := func(r *records) []string {
		var out []string
		for _, p := range r.patients {
			out = append(out, key(p.GetId()))
		}
		for _, c := range r.alerts {
			for _, v := range c.versions {
				out = append(out, key(v.GetId()))
			}
		}
		for _, tr := range r.treatments {
			out = append(out, key(tr.GetId()))
		}
		for _, a := range r.appointments {
			out = append(out, key(a.GetId()))
		}
		return out
	}
	if a, b := ids(first), ids(later); strings.Join(a, ",") != strings.Join(b, ",") {
		t.Fatal("ids differ between runs")
	}
}

func TestMissingSkipsWhatTheServerHas(t *testing.T) {
	_, planned := testPlan(t, time.Now())
	have := &onServer{
		patients:   map[string]bool{key(planned.patients[0].GetId()): true},
		treatments: map[string]bool{}, appointments: map[string]bool{},
		alerts: map[string][]byte{},
	}
	var edited alertChain
	for _, c := range planned.alerts {
		if len(c.versions) == 2 {
			edited = c
			break
		}
	}
	// The server has the first version of the edited alert: only the second is sent.
	have.alerts[key(edited.entryID)] = edited.versions[0].GetId()

	out := missing(planned, have)
	if len(out.patients) != len(planned.patients)-1 {
		t.Errorf("%d patients to send, want %d", len(out.patients), len(planned.patients)-1)
	}
	for _, c := range out.alerts {
		if bytes.Equal(c.entryID, edited.entryID) && (len(c.versions) != 1 || !bytes.Equal(c.versions[0].GetId(), edited.versions[1].GetId())) {
			t.Error("the edited alert should send only its second version")
		}
	}

	// An alert someone else changed since is left alone.
	if versions := missingVersions(edited, stableID(testLicense, "other", "x")); versions != nil {
		t.Error("an alert changed elsewhere is sent again")
	}
}

func TestPushRequestsKeepTheServerLimitAndOrder(t *testing.T) {
	_, planned := testPlan(t, time.Now())
	requests := pushRequests(planned)
	if len(requests[0].GetPatients()) == 0 {
		t.Fatal("patients must come first")
	}
	for _, r := range requests {
		total := len(r.GetPatients()) + len(r.GetTreatments()) + len(r.GetMedicalAlerts()) + len(r.GetAppointments())
		if total > maxPushRecords {
			t.Fatalf("a request has %d records", total)
		}
	}
}

func TestLocalServerURL(t *testing.T) {
	for _, ok := range []string{"http://localhost:8080", "http://127.0.0.1:8080/", "http://[::1]:9000"} {
		if _, err := localServerURL(ok); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}
	for _, refused := range []string{
		"https://localhost:8080", "http://example.com:8080", "http://192.168.1.10:8080",
		"http://localhost:8080/api", "http://user@localhost:8080", "localhost:8080",
	} {
		if _, err := localServerURL(refused); err == nil {
			t.Errorf("%s accepted", refused)
		}
	}
}

func TestPasswords(t *testing.T) {
	value, err := generatePassword(generatedPasswordLength)
	if err != nil {
		t.Fatal(err)
	}
	if !strongEnough(value) || len(value) != generatedPasswordLength {
		t.Errorf("generated password breaks the server's rule")
	}
	for _, weak := range []string{"short1A", "alllowercase1", "ALLUPPERCASE1", "NoDigitsHere"} {
		if strongEnough(weak) {
			t.Errorf("%q passes the rule", weak)
		}
	}

	dir := t.TempDir()
	p, err := preparePassword("", dir, testLicense, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := p.save(); err != nil {
		t.Fatal(err)
	}
	if err := p.save(); err != nil {
		t.Fatal("a second save should do nothing:", err)
	}
	read, err := readPassword(p.path)
	if err != nil || read != p.value {
		t.Fatalf("read back %v", err)
	}
	if err := p.discard(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p.path); !os.IsNotExist(err) {
		t.Error("discard left the file")
	}

	if _, err := preparePassword("", "", testLicense, time.Now()); err == nil {
		t.Error("no password folder accepted")
	}
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := preparePassword("", filepath.Join(repo, "secrets"), testLicense, time.Now()); err == nil {
		t.Error("a password folder inside a Git repository accepted")
	}
}

func TestTeeth(t *testing.T) {
	if got := formatTeeth(allTeeth()); len(got) != 95 || !strings.HasPrefix(got, "11,12") || !strings.HasSuffix(got, "47,48") {
		t.Errorf("all teeth = %q", got)
	}
	if got := formatTeeth([]tooth{{2, 1}, {1, 2}, {1, 1}}); got != "11,12,21" {
		t.Errorf("teeth = %q, want sorted", got)
	}
}

func TestFill(t *testing.T) {
	got := fill("abc def", 20)
	if utf8.RuneCountInString(got) != 20 || strings.HasSuffix(got, " ") {
		t.Errorf("fill = %q", got)
	}
}

func TestParseOptions(t *testing.T) {
	if _, err := parseOptions([]string{"-clinic-license", "THIS-LICENSE-IS-TOO-LONG"}); err == nil {
		t.Error("a license too long for the usernames accepted")
	}
	if _, err := parseOptions([]string{"-clinic-license", "bad license"}); err == nil {
		t.Error("an invalid license accepted")
	}
	o, err := parseOptions(nil)
	if err != nil || o.server != defaultServer || o.license != defaultLicense || o.dryRun {
		t.Errorf("defaults: %+v, %v", o, err)
	}
}

func TestTransportConnectsOnlyToLoopback(t *testing.T) {
	loopback := []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}, {IP: net.ParseIP("::1")}}
	if err := requireLoopback("localhost", loopback); err != nil {
		t.Errorf("loopback refused: %v", err)
	}
	for _, ips := range [][]net.IPAddr{
		nil,
		{{IP: net.ParseIP("192.0.2.10")}},
		{{IP: net.ParseIP("127.0.0.1")}, {IP: net.ParseIP("203.0.113.5")}},
	} {
		if err := requireLoopback("localhost", ips); err == nil {
			t.Errorf("%v accepted", ips)
		}
	}
	// Through the real client: an IP literal outside loopback is refused before any
	// packet is sent (192.0.2.0/24 is reserved for documentation).
	_, err := newHTTPClient().Get("http://192.0.2.10:8080/")
	if err == nil || !strings.Contains(err.Error(), "not a loopback address") {
		t.Errorf("non-loopback dial: %v", err)
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	followed := false
	mux := http.NewServeMux()
	mux.HandleFunc("/start", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/elsewhere", func(http.ResponseWriter, *http.Request) { followed = true })
	server := httptest.NewUnstartedServer(mux)
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	defer server.Close()

	res, err := newHTTPClient().Get(server.URL + "/start")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusTemporaryRedirect || followed {
		t.Errorf("status %d, followed %v: the redirect must not be followed", res.StatusCode, followed)
	}
	if res.ProtoMajor != 2 {
		t.Errorf("protocol %s, want HTTP/2 cleartext", res.Proto)
	}
}

// The server stores the MAC addresses in a NOT NULL column and fails with an
// internal error when none is sent (found in the first run against the dev server).
func TestMachineInfoHasALocallyAdministeredMAC(t *testing.T) {
	info := machineInfo(testLicense, seedHostname, defaultAppVersion)
	if err := protovalidate.Validate(info); err != nil {
		t.Fatal(err)
	}
	macs := info.GetMacAddresses()
	if len(macs) != 1 || !strings.HasPrefix(macs[0], "02:00:00:") || len(macs[0]) != 17 {
		t.Errorf("MAC addresses = %q, want one locally administered address", macs)
	}
}
