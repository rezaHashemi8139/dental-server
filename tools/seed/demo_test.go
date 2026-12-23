package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/gen/dental/v1/dentalv1connect"
)

const demoTestLicense = "DEMO-TEST"

// 2026-12-18 is a Friday: the day of the run may fall on the weekend.
var demoTestNow = time.Date(2026, 12, 18, 10, 0, 0, 0, clinicTime)

func sampleDemo(t *testing.T) *dataset {
	t.Helper()
	ds, err := loadDataset(filepath.Join("testdata", "demo-sample.json"))
	if err != nil {
		t.Fatal(err)
	}
	return ds
}

func demoSeeder(ds *dataset, now time.Time) *seeder {
	return &seeder{ds: ds, license: demoTestLicense, appVersion: defaultAppVersion, now: now, people: people{}, out: &bytes.Buffer{}}
}

// validatedPlan builds the placeholder plan and checks every request against the protos.
func validatedPlan(t *testing.T, s *seeder) *records {
	t.Helper()
	planned, messages := s.placeholderPlan(1)
	for _, m := range messages {
		if err := protovalidate.Validate(m); err != nil {
			t.Fatalf("%T breaks a server rule: %v", m, err)
		}
	}
	return planned
}

// The QA dataset builds exactly the same requests as before the demo change
// (fingerprint taken on commit 13c130f with the same inputs).
func TestQADatasetOutputIsUnchanged(t *testing.T) {
	ds, err := loadDataset("")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	s := &seeder{ds: ds, license: defaultLicense, appVersion: defaultAppVersion, now: now, people: people{}}
	_, messages := s.placeholderPlan(7)
	types := []*dentalv1.TreatmentType{
		{Id: stableID("x", "t", "1"), Name: "a", Active: true},
		{Id: stableID("x", "t", "2"), Name: "b", Active: true},
		{Id: stableID("x", "t", "3"), Name: "c", Active: false},
	}
	for _, request := range pushRequests(newPlanner(ds, defaultLicense, now, s.people, types).build()) {
		messages = append(messages, request)
	}
	sum := sha256.New()
	for _, m := range messages {
		b, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		sum.Write(b)
	}
	const want = "40eac42e5f24416dbc2768e5135f3b1d6521c9b040dce5d3af95f26f9623cf2d"
	if got := hex.EncodeToString(sum.Sum(nil)); got != want || len(messages) != 26 {
		t.Errorf("QA requests changed: %s (%d messages)", got, len(messages))
	}
	if s.hostname() != seedHostname || s.username(ownerKey) != "qa-seed-001.owner" || !strings.HasPrefix(medicalCode(defaultLicense, "dr1"), "QA-") {
		t.Error("QA computer name, usernames or medical codes changed")
	}
}

func TestDatasetLicenseCoupling(t *testing.T) {
	demo := sampleDemo(t)
	qa, err := loadDataset("")
	if err != nil {
		t.Fatal(err)
	}
	if err := checkLicenseFitsDataset(demo, "QA-SEED-001"); err == nil {
		t.Error("a demo dataset accepted with a QA license")
	}
	if err := checkLicenseFitsDataset(qa, "DEMO-0001"); err == nil {
		t.Error("the QA dataset accepted with a demo license")
	}
	if err := checkLicenseFitsDataset(demo, "demo-0001"); err != nil {
		t.Errorf("a demo license in lower case refused: %v", err)
	}
	qa.ComputerName = "SOME-PC"
	if err := checkLicenseFitsDataset(qa, "QA-SEED-001"); err == nil {
		t.Error("a computer name accepted for a QA license")
	}
	// The computer name is the dataset's for a demo license only; the other machine fields stay the seed's.
	s := demoSeeder(demo, demoTestNow)
	info := machineInfo(s.license, s.hostname(), s.appVersion)
	if info.GetHostname() != "SAMPLE-PC" || info.GetOsName() != "dental-server tools/seed" || !strings.HasPrefix(info.GetMacAddresses()[0], "02:00:00:") {
		t.Errorf("machine info = %v", info)
	}
	s.license = "QA-SEED-001"
	if s.hostname() != seedHostname {
		t.Error("a QA license got the dataset's computer name")
	}
}

func TestDemoPlanFollowsTheLists(t *testing.T) {
	s := demoSeeder(sampleDemo(t), demoTestNow)
	planned := validatedPlan(t, s)
	if len(planned.patients) != 2 || len(planned.alerts) != 2 || len(planned.treatments) != 4 || len(planned.appointments) != 4 {
		t.Fatalf("%d patients, %d alerts, %d treatments, %d appointments", len(planned.patients), len(planned.alerts),
			len(planned.treatments), len(planned.appointments))
	}
	typeID := func(name string) []byte { return stableID(s.license, "placeholder-type", name) }
	at := func(ts *timestamppb.Timestamp) time.Time { return ts.AsTime().In(clinicTime) }

	// D-14 and D-7 are Fridays: both move to the Thursday before.
	exam, xray, filling, recent := planned.treatments[0], planned.treatments[1], planned.treatments[2], planned.treatments[3]
	if d := at(exam.GetPerformedAt()); d.Format(time.DateOnly) != "2026-12-03" || d.Hour() < 9 || d.Hour() > 11 {
		t.Errorf("owner's exam at %v, want Thursday 2026-12-03 in the morning", d)
	}
	if !at(xray.GetPerformedAt()).Equal(at(exam.GetPerformedAt()).Add(sameDayGap)) {
		t.Error("the second treatment of a day should follow the first")
	}
	if d := at(filling.GetPerformedAt()); d.Format(time.DateOnly) != "2026-12-10" || d.Hour() < 16 || d.Hour() > 18 {
		t.Errorf("dr2's filling at %v, want Thursday 2026-12-10 in the evening", d)
	}
	if d := at(recent.GetPerformedAt()); d.Format(time.DateOnly) != "2026-12-15" {
		t.Errorf("D-3 at %v", d)
	}
	if !bytes.Equal(filling.GetTreatmentTypeId(), typeID(s.ds.Patients[0].TreatmentList[2].Type)) ||
		filling.GetTooth() != "24,25" || filling.GetProcedure() == "" || filling.GetNotes() != "" {
		t.Errorf("filling = %v", filling)
	}
	for _, tr := range planned.treatments {
		if !bytes.Equal(tr.GetPerformedBy(), tr.GetRecordedBy()) || len(tr.GetPerformedBy()) != 16 || tr.GetDeletedAt() != nil {
			t.Errorf("treatment %x: performed by %x, recorded by %x", tr.GetId(), tr.GetPerformedBy(), tr.GetRecordedBy())
		}
		if tr.GetUpdatedAt().AsTime().After(demoTestNow) {
			t.Errorf("treatment %x changed in the future", tr.GetId())
		}
	}

	want := []string{"2026-12-18 09:30", "2026-12-19 17:00", "2026-12-18 09:30", "2026-12-24 11:00"}
	for i, a := range planned.appointments {
		if got := at(a.GetScheduledAt()).Format("2006-01-02 15:04"); got != want[i] {
			t.Errorf("appointment %d at %s, want %s", i, got, want[i])
		}
		if len(a.GetDoctorId()) != 16 || a.GetDeletedAt() != nil || a.GetUpdatedAt().AsTime().After(demoTestNow.Add(-time.Hour)) {
			t.Errorf("appointment %d: doctor %x, cancelled %v, booked %v", i, a.GetDoctorId(), a.GetDeletedAt(), a.GetUpdatedAt().AsTime())
		}
	}
	if !bytes.Equal(planned.appointments[1].GetRecordedBy(), s.people[ownerKey]) {
		t.Error("bookedBy owner not kept")
	}
	for _, chain := range planned.alerts {
		if len(chain.versions) != 1 {
			t.Error("demo alerts have one version")
		}
	}

	// A later day builds the same ids (idempotent) and moves the appointments with it.
	later := demoSeeder(s.ds, demoTestNow.AddDate(0, 0, 4))
	again := validatedPlan(t, later)
	for i := range planned.appointments {
		if !bytes.Equal(planned.appointments[i].GetId(), again.appointments[i].GetId()) {
			t.Fatal("appointment ids depend on the run date")
		}
	}
	if at(again.appointments[0].GetScheduledAt()).Format(time.DateOnly) != "2026-12-22" {
		t.Errorf("day 0 four days later is %v", at(again.appointments[0].GetScheduledAt()))
	}
}

func TestWorkdaySkipsFridays(t *testing.T) {
	thursday := time.Date(2026, 12, 17, 15, 0, 0, 0, clinicTime)
	for n, want := range []string{"2026-12-17", "2026-12-19", "2026-12-20", "2026-12-21", "2026-12-22", "2026-12-23", "2026-12-24", "2026-12-26"} {
		if got := workday(thursday, n).Format(time.DateOnly); got != want {
			t.Errorf("workday %d = %s, want %s", n, got, want)
		}
	}
}

func TestDemoCodes(t *testing.T) {
	s := demoSeeder(sampleDemo(t), demoTestNow)
	if err := s.checkDemoCodes(); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"owner", "dr1", "dr2", "x", "y"} {
		code := medicalCode(demoTestLicense, key)
		if len(code) != 6 || code[0] == '0' || !digitsPattern.MatchString(code) {
			t.Errorf("demo medical code %q", code)
		}
	}
	if medicalCode(demoTestLicense, "dr1") == medicalCode("DEMO-OTHER", "dr1") {
		t.Error("medical codes do not depend on the license")
	}
	for i := range 10_000 {
		if code := nationalCode(demoTestLicense, "k"+hex.EncodeToString([]byte{byte(i), byte(i >> 8)})); isValidNationalCode(code) {
			t.Fatalf("demo national code %q is valid", code)
		}
	}
	// The QA clinics' codes as this tool builds them never meet the demo's (SEC D2).
	demo, err := s.collectCodes()
	if err != nil {
		t.Fatal(err)
	}
	qa, err := (&seeder{ds: mustQA(t), license: qaSecondLicense}).collectCodes()
	if err != nil {
		t.Fatal(err)
	}
	if err := overlap(demo, qa, qaSecondLicense); err != nil {
		t.Fatal(err)
	}
	for value := range demo.values {
		qa.values[value] = "planted"
		break
	}
	if err := overlap(demo, qa, qaSecondLicense); err == nil || !strings.Contains(err.Error(), "SEC D2") {
		t.Errorf("an overlap with a QA code was not found: %v", err)
	}
}

func mustQA(t *testing.T) *dataset {
	t.Helper()
	ds, err := loadDataset("")
	if err != nil {
		t.Fatal(err)
	}
	return ds
}

// Every rule of a demo dataset refuses a dataset that breaks it.
func TestDemoDatasetRules(t *testing.T) {
	persianLetter := string(rune(0x0628)) // a Persian letter (beh), so text checks pass
	cases := map[string]func(ds *dataset){
		"no comment":            func(ds *dataset) { ds.Comment = "" },
		"no dr1":                func(ds *dataset) { ds.Accounts[1].Key = "doctor" },
		"bad header":            func(ds *dataset) { ds.AccountsFileHeader = "one column" },
		"precise location":      func(ds *dataset) { ds.Clinic.Latitude = 35.7311 },
		"latin clinic name":     func(ds *dataset) { ds.Clinic.Name = "Dental" },
		"arabic yeh":            func(ds *dataset) { ds.Patients[0].LastName = persianLetter + "\u064A" },
		"arabic kaf":            func(ds *dataset) { ds.Patients[0].Alerts[0].Title = "\u0643" + persianLetter },
		"markup":                func(ds *dataset) { ds.Patients[0].MedicalNotes = "<b>" },
		"real-looking mobile":   func(ds *dataset) { ds.Patients[0].Phone = "09123456789" },
		"letters in a phone":    func(ds *dataset) { ds.Patients[0].Landline = "021-0000" },
		"real e-mail":           func(ds *dataset) { ds.Patients[0].Email = "someone@mail.ir" },
		"duplicate username":    func(ds *dataset) { ds.Accounts[2].Username = strings.ToUpper(ds.Accounts[1].Username) },
		"bad username":          func(ds *dataset) { ds.Accounts[2].Username = "has space" },
		"account not signed up": func(ds *dataset) { ds.Accounts[3].SignUp = false },
		"tab in a name":         func(ds *dataset) { ds.Accounts[3].FullName = persianLetter + "\t" + persianLetter },
		"unknown shift":         func(ds *dataset) { ds.Accounts[0].Shift = "night" },
		"foreign patient":       func(ds *dataset) { ds.Patients[1].IdentityKind = "foreign" },
		"random treatments":     func(ds *dataset) { ds.Patients[1].Treatments = 3 },
		"cancelled":             func(ds *dataset) { ds.Patients[1].CancelledAppointments = 1 },
		"edited alert":          func(ds *dataset) { ds.Patients[0].Alerts[0].Removed = true },
		"non-doctor treats":     func(ds *dataset) { ds.Patients[0].TreatmentList[0].Doctor = "reception" },
		"unknown doctor":        func(ds *dataset) { ds.Patients[0].AppointmentList[0].Doctor = "nobody" },
		"future treatment":      func(ds *dataset) { ds.Patients[0].TreatmentList[0].DaysAgo = 0 },
		"no type":               func(ds *dataset) { ds.Patients[0].TreatmentList[0].Type = "" },
		"unsorted teeth":        func(ds *dataset) { ds.Patients[0].TreatmentList[2].Teeth = "25,24" },
		"milk tooth":            func(ds *dataset) { ds.Patients[0].TreatmentList[2].Teeth = "51" },
		"bad time":              func(ds *dataset) { ds.Patients[0].AppointmentList[0].Time = "9:30" },
		"too far ahead":         func(ds *dataset) { ds.Patients[0].AppointmentList[0].Workday = maxWorkday + 1 },
		"double-booked doctor":  func(ds *dataset) { ds.Patients[1].AppointmentList[0].Doctor = "dr1" },
		"unknown booker":        func(ds *dataset) { ds.Patients[0].AppointmentList[0].BookedBy = "nobody" },
	}
	dir := t.TempDir()
	for name, mutate := range cases {
		ds := sampleDemo(t)
		mutate(ds)
		path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".json")
		data, err := json.Marshal(ds)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadDataset(path); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// The unchanged sample written the same way still loads.
	data, _ := json.Marshal(sampleDemo(t))
	path := filepath.Join(dir, "unchanged.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadDataset(path); err != nil {
		t.Errorf("unchanged sample refused: %v", err)
	}
}

func TestTakenListStopsOnAConflict(t *testing.T) {
	s := demoSeeder(sampleDemo(t), demoTestNow)
	write := func(lines ...string) map[string]bool {
		path := filepath.Join(t.TempDir(), "taken.txt")
		if err := os.WriteFile(path, []byte(utf8BOM+strings.Join(lines, "\r\n")), 0o600); err != nil {
			t.Fatal(err)
		}
		taken, err := readTakenList(path)
		if err != nil {
			t.Fatal(err)
		}
		return taken
	}
	if err := s.checkTaken(write("# usernames and codes on the server", "", "qa-seed-001.owner", "QA-123456", "someone")); err != nil {
		t.Errorf("no conflict, but: %v", err)
	}
	patientCode := nationalCode(demoTestLicense, "patient/S02")
	for what, value := range map[string]string{
		"username of account dr1":        "SAMPLE.DR1",
		"medical code of account dr2":    medicalCode(demoTestLicense, "dr2"),
		"identity code of patient S02":   patientCode,
		"identity code of account owner": nationalCode(demoTestLicense, "account/owner"),
	} {
		err := s.checkTaken(write("other", value))
		if err == nil || !strings.Contains(err.Error(), what) {
			t.Errorf("%s: %v", what, err)
		}
	}
	if _, err := readTakenList(filepath.Join(t.TempDir(), "missing.txt")); err == nil {
		t.Error("a missing list accepted")
	}
}

func openTestAccounts(t *testing.T, path string, ds *dataset) *accountsFile {
	t.Helper()
	s := demoSeeder(ds, demoTestNow)
	f, err := openAccountsFile(path, ds, s.username)
	if err != nil {
		t.Fatal(err)
	}
	f.checkFolder = func(string) error { return nil }
	return f
}

func TestAccountsFile(t *testing.T) {
	ds := sampleDemo(t)
	path := filepath.Join(t.TempDir(), "demo", "demo-accounts.txt")
	f := openTestAccounts(t, path, ds)
	if f.exists() || f.known(ownerKey) != "" || !f.strict() {
		t.Fatal("a new accounts file should be empty and strict")
	}
	owner, err := f.issue(ownerKey)
	if err != nil {
		t.Fatal(err)
	}
	dr1, err := f.issue("dr1")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{owner, dr1} {
		if len(p) != demoPasswordLength || !strongEnough(p) {
			t.Errorf("a generated password breaks F1")
		}
	}
	if owner == dr1 {
		t.Error("two accounts got the same password")
	}
	if again, _ := f.issue(ownerKey); again != owner {
		t.Error("a second issue changed the owner's password")
	}
	content, _ := os.ReadFile(path)
	text := string(content)
	if !strings.HasPrefix(text, utf8BOM+ds.AccountsFileHeader+"\r\n") || strings.Count(text, "\r\n") != 3 {
		t.Errorf("file layout wrong (%d lines)", strings.Count(text, "\r\n"))
	}
	if !strings.Contains(text, "\tsample.dr1\t") || !strings.Contains(text, ds.account("dr1").DesktopRole+"\r\n") {
		t.Error("a line lacks the username or the desktop role")
	}

	// A later run reads the passwords back.
	reread := openTestAccounts(t, path, ds)
	if reread.known(ownerKey) != owner || reread.known("dr1") != dr1 || reread.known("dr2") != "" {
		t.Error("read back wrong")
	}
	// A refused account's line is withdrawn; the others stay.
	dr2, err := reread.issue("dr2")
	if err != nil {
		t.Fatal(err)
	}
	if err := reread.withdraw("dr2"); err != nil {
		t.Fatal(err)
	}
	if err := reread.withdraw(ownerKey); err != nil { // not issued by this run: kept
		t.Fatal(err)
	}
	content, _ = os.ReadFile(path)
	if strings.Contains(string(content), "sample.dr2") || strings.Contains(string(content), dr2) || !strings.Contains(string(content), "sample.dr1") {
		t.Error("withdraw removed the wrong lines")
	}
	if matches, _ := filepath.Glob(path + ".tmp-*"); len(matches) != 0 {
		t.Error("a temporary file was left")
	}

	// A file this run created for an owner who was refused is removed.
	other := filepath.Join(t.TempDir(), "new.txt")
	g := openTestAccounts(t, other, ds)
	if _, err := g.issue(ownerKey); err != nil {
		t.Fatal(err)
	}
	if err := g.withdraw(ownerKey); err != nil || g.exists() {
		t.Errorf("the refused owner's file is still there (%v)", err)
	}

	// Errors name a line, never what is in it.
	for name, body := range map[string]string{
		"header":   "something else\r\n",
		"columns":  ds.AccountsFileHeader + "\r\nonly\ttwo\r\n",
		"unknown":  ds.AccountsFileHeader + "\r\na\tb\tstranger\tPassword123x\te\r\n",
		"weak":     ds.AccountsFileHeader + "\r\na\tb\tsample.dr1\tweakpassword\te\r\n",
		"twice":    ds.AccountsFileHeader + "\r\na\tb\tsample.dr1\tPassword123x\te\r\na\tb\tsample.dr1\tPassword123y\te\r\n",
		"empty":    "",
		"no lines": utf8BOM,
	} {
		bad := filepath.Join(t.TempDir(), "bad.txt")
		if err := os.WriteFile(bad, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := openAccountsFile(bad, ds, demoSeeder(ds, demoTestNow).username)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		for _, secret := range []string{"Password123", "weakpassword", "stranger"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s: the error repeats the file's content", name)
			}
		}
	}

	// Never inside a Git work tree (F2).
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := openAccountsFile(filepath.Join(repo, "secrets", "a.txt"), ds, demoSeeder(ds, demoTestNow).username); err == nil {
		t.Error("an accounts file inside a Git repository accepted")
	}
	// The folder check runs before the first write, and a refused folder gets no file.
	h := openTestAccounts(t, filepath.Join(t.TempDir(), "open", "a.txt"), ds)
	h.checkFolder = func(string) error { return errors.New("Everyone may enter") }
	if _, err := h.issue(ownerKey); err == nil || h.exists() {
		t.Error("a password was written to a folder that failed the access check")
	}
}

func TestCheckSIDs(t *testing.T) {
	ok := "S-1-5-18\r\nS-1-5-32-544\r\nS-1-5-21-1-2-3-1001\r\n"
	if err := checkSIDs("x", ok); err != nil {
		t.Errorf("owner-only rules refused: %v", err)
	}
	for _, sid := range []string{"S-1-1-0", "S-1-5-32-545", "S-1-5-11", "S-1-5-32-546", "S-1-5-7"} {
		if err := checkSIDs("x", ok+sid+"\r\n"); err == nil {
			t.Errorf("%s accepted", sid)
		}
	}
	if err := checkSIDs("x", ""); err == nil {
		t.Error("no rules read, but accepted")
	}
}

// The real check, on a fresh folder in this user's temporary folder (private on
// Windows) and on one opened to Everyone.
func TestCheckPrivateFolderOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("the access check runs on Windows only")
	}
	dir := t.TempDir()
	if err := checkPrivateFolder(dir); err != nil {
		t.Fatalf("a private temporary folder refused: %v", err)
	}
	// PowerShell is the system's, by its full path (SEC N-5); without SystemRoot the check fails closed.
	if path, err := windowsPowerShell(); err != nil || !strings.HasSuffix(strings.ToLower(path), `\system32\windowspowershell\v1.0\powershell.exe`) {
		t.Errorf("PowerShell path %q, %v", path, err)
	}
	t.Setenv("SystemRoot", "")
	if err := checkPrivateFolder(dir); err == nil {
		t.Error("the check ran without SystemRoot")
	}
}

func TestAppointmentsToMove(t *testing.T) {
	s := demoSeeder(sampleDemo(t), demoTestNow)
	first := validatedPlan(t, s)
	server := map[string]*dentalv1.Appointment{}
	for _, a := range first.appointments[:3] { // the last one never reached the server
		server[key(a.GetId())] = proto.Clone(a).(*dentalv1.Appointment)
	}
	server[key(first.appointments[1].GetId())].DeletedAt = timestamppb.New(demoTestNow) // cancelled in a demo
	foreign := &dentalv1.Appointment{Id: stableID("desktop", "x", "1"), ScheduledAt: timestamppb.New(demoTestNow)}
	server[key(foreign.GetId())] = foreign

	// Same day: only the cancelled one comes back.
	moves, inPlace, absent := appointmentsToMove(first.appointments, server, demoTestNow)
	if len(moves) != 1 || inPlace != 2 || absent != 1 || moves[0].GetDeletedAt() != nil {
		t.Fatalf("same day: %d moves, %d in place, %d absent", len(moves), inPlace, absent)
	}

	// A week later: all on the server move to the new day 0, newer than any change.
	later := demoTestNow.AddDate(0, 0, 7)
	next := validatedPlan(t, demoSeeder(s.ds, later))
	moves, inPlace, absent = appointmentsToMove(next.appointments, server, later)
	if len(moves) != 3 || inPlace != 0 || absent != 1 {
		t.Fatalf("a week later: %d moves, %d in place, %d absent", len(moves), inPlace, absent)
	}
	for i, m := range moves {
		if !m.GetScheduledAt().AsTime().Equal(next.appointments[i].GetScheduledAt().AsTime()) || !m.GetUpdatedAt().AsTime().Equal(later) {
			t.Errorf("move %d: at %v, changed %v", i, m.GetScheduledAt().AsTime(), m.GetUpdatedAt().AsTime())
		}
		if bytes.Equal(m.GetId(), foreign.GetId()) {
			t.Error("an appointment booked on a desktop was moved")
		}
		if err := protovalidate.Validate(m); err != nil {
			t.Error(err)
		}
	}
}

func TestParseDemoOptions(t *testing.T) {
	o, err := parseOptions([]string{"-dataset", "d.json", "-clinic-license", "DEMO-0001", "-accounts-file", "a.txt", "-taken-list", "t.txt", "-move-appointments"})
	if err != nil || o.dataset != "d.json" || o.accountsFile != "a.txt" || o.takenList != "t.txt" || !o.moveAppointments {
		t.Errorf("%+v, %v", o, err)
	}
	if _, err := parseOptions([]string{"-dry-run", "-move-appointments"}); err == nil {
		t.Error("-move-appointments with -dry-run accepted")
	}
	o, _ = parseOptions(nil)
	if o.dataset != "" || o.accountsFile != "" || o.moveAppointments {
		t.Error("the default is no longer the QA dataset")
	}
}

// run refuses what does not fit before it reaches the server.
func TestRunRefusesMismatchedFlags(t *testing.T) {
	// A demo dataset lives outside every repository (SEC D8): copy the fixture out.
	inRepo := filepath.Join("testdata", "demo-sample.json")
	content, err := os.ReadFile(inRepo)
	if err != nil {
		t.Fatal(err)
	}
	sample := filepath.Join(t.TempDir(), "demo.json")
	if err := os.WriteFile(sample, content, 0o600); err != nil {
		t.Fatal(err)
	}
	taken := filepath.Join(t.TempDir(), "taken.txt")
	if err := os.WriteFile(taken, []byte("someone\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	conflict := filepath.Join(t.TempDir(), "conflict.txt")
	if err := os.WriteFile(conflict, []byte("sample.dr2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := newFakeServer(sampleDemo(t))
	url := fake.start(t)

	// The dry run checks everything without changing anything.
	var out bytes.Buffer
	if err := run(context.Background(), []string{"-server", url, "-dataset", sample, "-clinic-license", demoTestLicense,
		"-taken-list", taken, "-dry-run"}, &out); err != nil {
		t.Fatalf("demo dry run: %v", err)
	}
	for _, want := range []string{"pass the server's validation rules", "Computer name of the seed installation: SAMPLE-PC",
		"QA-SEED-001 and QASEED002", "None of the run's usernames", "sample.dr1"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("dry run output lacks %q", want)
		}
	}
	if len(fake.users) != 0 || len(fake.patients) != 0 {
		t.Error("the dry run changed the server")
	}

	for name, args := range map[string][]string{
		"dataset inside a repository": {"-server", url, "-dataset", inRepo, "-clinic-license", demoTestLicense, "-taken-list", taken, "-dry-run"},
		"conflict in the dry run":     {"-server", url, "-dataset", sample, "-clinic-license", demoTestLicense, "-taken-list", conflict, "-dry-run"},
		"conflict in a real run": {"-server", url, "-dataset", sample, "-clinic-license", demoTestLicense, "-taken-list", conflict,
			"-accounts-file", filepath.Join(t.TempDir(), "a.txt")},
		"demo with QA license":        {"-dataset", sample},
		"QA with demo license":        {"-clinic-license", "DEMO-0001", "-dry-run"},
		"accounts file for QA":        {"-accounts-file", "a.txt", "-dry-run"},
		"move for QA":                 {"-move-appointments"},
		"password dir for demo":       {"-dataset", sample, "-clinic-license", demoTestLicense, "-password-dir", t.TempDir()},
		"demo dry run, no list":       {"-dataset", sample, "-clinic-license", demoTestLicense, "-dry-run"},
		"demo run, no accounts":       {"-dataset", sample, "-clinic-license", demoTestLicense},
		"first demo run, no list":     {"-dataset", sample, "-clinic-license", demoTestLicense, "-accounts-file", filepath.Join(t.TempDir(), "a.txt")},
		"server not on this computer": {"-server", "http://192.0.2.1:8080", "-dataset", sample, "-clinic-license", demoTestLicense},
	} {
		if err := run(context.Background(), args, &bytes.Buffer{}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The real demo dataset (outside this repository, SEC D8), when this computer has
// it: the content of demo-content.md, valid for the server, with sound codes.
func TestTheDemoDataset(t *testing.T) {
	path := findDemoDataset()
	if path == "" {
		t.Skip("company/qa/seed/demo-dataset.json not found above this folder (set SEED_DEMO_DATASET)")
	}
	ds, err := loadDataset(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ToUpper(ds.Comment), "INVENTED") {
		t.Error("the dataset does not say it is invented (SEC D7)")
	}
	s := &seeder{ds: ds, license: "DEMO-0001", appVersion: defaultAppVersion, now: demoTestNow, people: people{}}
	if err := checkLicenseFitsDataset(ds, s.license); err != nil {
		t.Fatal(err)
	}
	if err := s.checkDemoCodes(); err != nil {
		t.Fatal(err)
	}
	planned := validatedPlan(t, s)

	var keys, usernames []string
	for _, a := range ds.Accounts {
		keys = append(keys, a.Key)
		usernames = append(usernames, a.Username)
	}
	if strings.Join(keys, ",") != "owner,dr1,dr2,reception,accountant,assistant" ||
		strings.Join(usernames, ",") != "farzaneh,kamali,sadri,salehi,bahrami,karimi" {
		t.Errorf("accounts %v %v", keys, usernames)
	}
	if s.hostname() != "PAZIRESH-PC" {
		t.Errorf("computer name %q", s.hostname())
	}
	withAlerts := map[string]int{}
	critical := map[string]int{}
	for _, c := range planned.alerts {
		withAlerts[c.patientKey]++
		if c.versions[0].GetSeverity() == dentalv1.MedicalAlertSeverity_MEDICAL_ALERT_SEVERITY_CRITICAL {
			critical[c.patientKey]++
		}
	}
	if len(planned.patients) != 30 || len(planned.alerts) != 11 || len(withAlerts) != 7 || critical["D02"] != 2 ||
		len(planned.treatments) != 65 || len(planned.appointments) != 35 {
		t.Errorf("%d patients, %d alerts on %d patients (D02 critical %d), %d treatments, %d appointments",
			len(planned.patients), len(planned.alerts), len(withAlerts), critical["D02"], len(planned.treatments), len(planned.appointments))
	}
	today := 0
	for _, a := range planned.appointments {
		if a.GetScheduledAt().AsTime().In(clinicTime).Format(time.DateOnly) == "2026-12-18" {
			today++
		}
	}
	if today != 14 {
		t.Errorf("%d appointments today, want 14", today)
	}
	if n := len(treatmentTypeNames(ds)); n != 15 {
		t.Errorf("%d treatment types named, want the 15 of demo-content.md section 5", n)
	}
}

func findDemoDataset() string {
	if path := os.Getenv("SEED_DEMO_DATASET"); path != "" {
		return path
	}
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for {
		path := filepath.Join(dir, "company", "qa", "seed", "demo-dataset.json")
		if _, err := os.Stat(path); err == nil {
			return path
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// fakeServer is an in-memory stand-in for the server's account, installation and
// sync rules that the seed relies on. It holds only invented test data.
type fakeServer struct {
	dentalv1connect.UnimplementedInstallationServiceHandler
	dentalv1connect.UnimplementedAuthServiceHandler
	dentalv1connect.UnimplementedMemberServiceHandler
	dentalv1connect.UnimplementedSyncServiceHandler

	mu                sync.Mutex
	province, city    string
	users             []*fakeUser
	members           map[string]bool
	license           string
	ownerID           []byte
	types             []*dentalv1.TreatmentType
	patients, alerts  map[string]proto.Message
	treatments        map[string]proto.Message
	appointments      map[string]*dentalv1.Appointment
	created, signedUp []string
}

type fakeUser struct {
	id                           []byte
	identity, username, password string
	medicalCode                  string
	isDoctor                     bool
}

func newFakeServer(ds *dataset) *fakeServer {
	return &fakeServer{
		province: ds.Clinic.ProvinceName, city: ds.Clinic.CityName, members: map[string]bool{},
		patients: map[string]proto.Message{}, alerts: map[string]proto.Message{}, treatments: map[string]proto.Message{},
		appointments: map[string]*dentalv1.Appointment{},
	}
}

func reason(code connect.Code, r string) error { return connect.NewError(code, errors.New(r)) }

func randomID() []byte {
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	return id
}

func (f *fakeServer) addUser(u *fakeUser) *fakeUser {
	if u.id == nil {
		u.id = randomID()
	}
	f.users = append(f.users, u)
	return u
}

func (f *fakeServer) find(match func(*fakeUser) bool) *fakeUser {
	for _, u := range f.users {
		if match(u) {
			return u
		}
	}
	return nil
}

func (f *fakeServer) byUsername(name string) *fakeUser {
	return f.find(func(u *fakeUser) bool { return u.username != "" && strings.EqualFold(u.username, name) })
}

func (f *fakeServer) checkCredentials(name, password string) (*fakeUser, error) {
	u := f.byUsername(name)
	if u == nil || u.password != password {
		return nil, reason(connect.CodeUnauthenticated, "invalid_credentials")
	}
	return u, nil
}

func (f *fakeServer) ListCities(context.Context, *dentalv1.ListCitiesRequest) (*dentalv1.ListCitiesResponse, error) {
	return &dentalv1.ListCitiesResponse{Provinces: []*dentalv1.Province{{Id: 1, Name: f.province, Cities: []*dentalv1.City{{Id: 7, Name: f.city}}}}}, nil
}

func (f *fakeServer) ListMyClinics(_ context.Context, r *dentalv1.ListMyClinicsRequest) (*dentalv1.ListMyClinicsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, err := f.checkCredentials(r.GetUsername(), r.GetPassword())
	if err != nil {
		return nil, err
	}
	res := &dentalv1.ListMyClinicsResponse{User: &dentalv1.User{Id: u.id, Username: u.username}, SubscriptionEndsAt: timestamppb.Now()}
	if bytes.Equal(u.id, f.ownerID) {
		res.Clinics = []*dentalv1.MyClinic{{LicenseNumber: f.license, IsOwner: true}}
	}
	return res, nil
}

func (f *fakeServer) Register(_ context.Context, r *dentalv1.RegisterRequest) (*dentalv1.RegisterResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if o := r.GetNewOwner(); o != nil {
		if f.byUsername(o.GetUsername()) != nil {
			return nil, reason(connect.CodeAlreadyExists, "username_taken")
		}
		if f.find(func(u *fakeUser) bool { return u.identity == o.GetIdentity().GetNumber() }) != nil {
			return nil, reason(connect.CodeAlreadyExists, "identity_taken")
		}
		owner := f.addUser(&fakeUser{identity: o.GetIdentity().GetNumber(), username: o.GetUsername(), password: o.GetPassword()})
		f.ownerID, f.license = owner.id, r.GetClinic().GetLicenseNumber()
		f.members[key(owner.id)] = true
	} else if _, err := f.checkCredentials(r.GetExistingOwner().GetUsername(), r.GetExistingOwner().GetPassword()); err != nil {
		return nil, err
	}
	return &dentalv1.RegisterResponse{InstallationId: randomID(), InstallationSecret: append(randomID(), randomID()...)}, nil
}

func (f *fakeServer) Deactivate(context.Context, *dentalv1.DeactivateRequest) (*dentalv1.DeactivateResponse, error) {
	return &dentalv1.DeactivateResponse{}, nil
}

func (f *fakeServer) Login(_ context.Context, r *dentalv1.LoginRequest) (*dentalv1.LoginResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, err := f.checkCredentials(r.GetUsername(), r.GetPassword())
	if err != nil {
		return nil, err
	}
	return &dentalv1.LoginResponse{SessionToken: "session", User: &dentalv1.User{Id: u.id, Username: u.username}}, nil
}

func (f *fakeServer) SignUp(_ context.Context, r *dentalv1.SignUpRequest) (*dentalv1.SignUpResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.byUsername(r.GetUsername()) != nil {
		return nil, reason(connect.CodeAlreadyExists, "username_taken")
	}
	u := f.find(func(u *fakeUser) bool { return u.identity == r.GetIdentity().GetNumber() })
	if u == nil {
		u = f.addUser(&fakeUser{identity: r.GetIdentity().GetNumber()})
	}
	u.username, u.password = r.GetUsername(), r.GetPassword()
	f.signedUp = append(f.signedUp, r.GetUsername())
	return &dentalv1.SignUpResponse{}, nil
}

func (f *fakeServer) ListMembers(context.Context, *dentalv1.ListMembersRequest) (*dentalv1.ListMembersResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	res := &dentalv1.ListMembersResponse{}
	for _, u := range f.users {
		if f.members[key(u.id)] {
			res.Members = append(res.Members, &dentalv1.Member{User: &dentalv1.User{Id: u.id, Username: u.username}, IsDoctor: u.isDoctor, BirthDate: "1970-01-01"})
		}
	}
	return res, nil
}

func (f *fakeServer) FindUser(_ context.Context, r *dentalv1.FindUserRequest) (*dentalv1.FindUserResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.find(func(u *fakeUser) bool { return u.identity == r.GetIdentity().GetNumber() })
	if u == nil {
		return nil, reason(connect.CodeNotFound, "user_not_found")
	}
	return &dentalv1.FindUserResponse{User: &dentalv1.User{Id: u.id, Username: u.username}, IsDoctor: u.isDoctor}, nil
}

func (f *fakeServer) medicalCodeTaken(code string, except []byte) bool {
	return code != "" && f.find(func(u *fakeUser) bool { return strings.EqualFold(u.medicalCode, code) && !bytes.Equal(u.id, except) }) != nil
}

func (f *fakeServer) CreateUser(_ context.Context, r *dentalv1.CreateUserRequest) (*dentalv1.CreateUserResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u := f.find(func(u *fakeUser) bool { return u.identity == r.GetIdentity().GetNumber() }); u != nil {
		return &dentalv1.CreateUserResponse{User: &dentalv1.User{Id: u.id, Username: u.username}, Created: false, IsDoctor: u.isDoctor}, nil
	}
	if f.medicalCodeTaken(r.GetMedicalCode(), nil) {
		return nil, reason(connect.CodeAlreadyExists, "medical_code_taken")
	}
	u := f.addUser(&fakeUser{identity: r.GetIdentity().GetNumber(), medicalCode: r.GetMedicalCode(), isDoctor: r.GetIsDoctor()})
	f.created = append(f.created, r.GetFullName())
	return &dentalv1.CreateUserResponse{User: &dentalv1.User{Id: u.id}, Created: true, IsDoctor: u.isDoctor}, nil
}

func (f *fakeServer) AddMember(_ context.Context, r *dentalv1.AddMemberRequest) (*dentalv1.AddMemberResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.members[key(r.GetUserId())] = true
	return &dentalv1.AddMemberResponse{}, nil
}

func (f *fakeServer) SetMemberDoctor(_ context.Context, r *dentalv1.SetMemberDoctorRequest) (*dentalv1.SetMemberDoctorResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.medicalCodeTaken(r.GetMedicalCode(), r.GetUserId()) {
		return nil, reason(connect.CodeAlreadyExists, "medical_code_taken")
	}
	if u := f.find(func(u *fakeUser) bool { return bytes.Equal(u.id, r.GetUserId()) }); u != nil {
		u.isDoctor, u.medicalCode = true, r.GetMedicalCode()
	}
	return &dentalv1.SetMemberDoctorResponse{}, nil
}

func (f *fakeServer) SetMemberBirthDate(context.Context, *dentalv1.SetMemberBirthDateRequest) (*dentalv1.SetMemberBirthDateResponse, error) {
	return &dentalv1.SetMemberBirthDateResponse{}, nil
}

func (f *fakeServer) Push(_ context.Context, r *dentalv1.PushRequest) (*dentalv1.PushResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, p := range r.GetPatients() {
		f.patients[key(p.GetId())] = p
		n++
	}
	for _, a := range r.GetMedicalAlerts() {
		f.alerts[key(a.GetId())] = a
		n++
	}
	for _, t := range r.GetTreatments() {
		f.treatments[key(t.GetId())] = t
		n++
	}
	for _, a := range r.GetAppointments() {
		// The latest change wins, as on the server.
		if have := f.appointments[key(a.GetId())]; have == nil || have.GetUpdatedAt().AsTime().Before(a.GetUpdatedAt().AsTime()) {
			f.appointments[key(a.GetId())] = a
		}
		n++
	}
	return &dentalv1.PushResponse{Accepted: uint32(n)}, nil
}

func (f *fakeServer) Pull(context.Context, *dentalv1.PullRequest) (*dentalv1.PullResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	res := &dentalv1.PullResponse{TreatmentTypes: f.types, Revision: 1}
	for _, p := range f.patients {
		res.Patients = append(res.Patients, p.(*dentalv1.Patient))
	}
	for _, a := range f.alerts {
		res.MedicalAlerts = append(res.MedicalAlerts, a.(*dentalv1.MedicalAlert))
	}
	for _, t := range f.treatments {
		res.Treatments = append(res.Treatments, t.(*dentalv1.Treatment))
	}
	for _, a := range f.appointments {
		res.Appointments = append(res.Appointments, a)
	}
	return res, nil
}

// start serves the fake over HTTP/2 cleartext on loopback, as the dev server does.
func (f *fakeServer) start(t *testing.T) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(dentalv1connect.NewInstallationServiceHandler(f))
	mux.Handle(dentalv1connect.NewAuthServiceHandler(f))
	mux.Handle(dentalv1connect.NewMemberServiceHandler(f))
	mux.Handle(dentalv1connect.NewSyncServiceHandler(f))
	server := httptest.NewUnstartedServer(mux)
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	t.Cleanup(server.Close)
	return server.URL
}

func (f *fakeServer) offerTypes(ds *dataset) {
	for _, name := range treatmentTypeNames(ds) {
		f.types = append(f.types, &dentalv1.TreatmentType{Id: stableID("server", "type", name), Name: name, Active: true})
	}
}

// fakeDemoRun runs the seed (or the move) against the fake with the accounts file at path.
func fakeDemoRun(t *testing.T, url string, ds *dataset, path string, now time.Time, move bool) (*seeder, error) {
	t.Helper()
	s := demoSeeder(ds, now)
	s.c = newClient(url, defaultAppVersion)
	f, err := openAccountsFile(path, ds, s.username)
	if err != nil {
		t.Fatal(err)
	}
	f.checkFolder = func(string) error { return nil }
	s.creds = f
	if move {
		return s, s.moveAppointments(context.Background())
	}
	return s, s.seed(context.Background())
}

func TestDemoSeedAndMoveOnAFakeServer(t *testing.T) {
	ds := sampleDemo(t)
	fake := newFakeServer(ds)
	fake.offerTypes(ds)
	url := fake.start(t)
	path := filepath.Join(t.TempDir(), "demo", "demo-accounts.txt")

	s, err := fakeDemoRun(t, url, ds, path, demoTestNow, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(fake.patients) != 2 || len(fake.alerts) != 2 || len(fake.treatments) != 4 || len(fake.appointments) != 4 ||
		len(fake.signedUp) != 4 || len(fake.created) != 4 {
		t.Fatalf("server has %d patients, %d alerts, %d treatments, %d appointments; %d signed up, %d created",
			len(fake.patients), len(fake.alerts), len(fake.treatments), len(fake.appointments), len(fake.signedUp), len(fake.created))
	}
	for _, u := range fake.users {
		if u.password == "" || len(u.password) != demoPasswordLength {
			t.Errorf("account %s has no 12-character password", u.username)
		}
		if strings.Contains(s.out.(*bytes.Buffer).String(), u.password) {
			t.Error("a password was printed")
		}
	}
	if fake.byUsername("sample.dr1").medicalCode != medicalCode(demoTestLicense, "dr1") {
		t.Error("dr1's medical code is not the demo one")
	}

	// A second run reads the file back, logs every account in, and creates nothing.
	before := len(fake.created)
	again, err := fakeDemoRun(t, url, ds, path, demoTestNow, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(fake.created) != before || again.summary.accepted != 0 || len(fake.signedUp) != 4 {
		t.Errorf("second run: %d created, %d records sent, %d signed up", len(fake.created)-before, again.summary.accepted, len(fake.signedUp))
	}

	// Three days later, the move puts day 0 on the new today and creates nothing.
	later := demoTestNow.AddDate(0, 0, 3)
	if _, err := fakeDemoRun(t, url, ds, path, later, true); err != nil {
		t.Fatal(err)
	}
	want := validatedPlan(t, demoSeeder(ds, later))
	for _, a := range want.appointments {
		have := fake.appointments[key(a.GetId())]
		if have == nil || !have.GetScheduledAt().AsTime().Equal(a.GetScheduledAt().AsTime()) {
			t.Errorf("appointment %x not moved", a.GetId())
		}
	}
	if len(fake.appointments) != 4 || len(fake.created) != before || len(fake.treatments) != 4 {
		t.Error("the move created records or accounts")
	}

	// A password that no longer works stops the run with the username only (F5).
	fake.byUsername("sample.dr2").password = "ChangedElsewhere9"
	s3, err := fakeDemoRun(t, url, ds, path, demoTestNow, false)
	if err == nil || !strings.Contains(err.Error(), "sample.dr2") {
		t.Errorf("a failing login in the accounts file did not stop the run: %v", err)
	}
	for _, u := range fake.users {
		if strings.Contains(err.Error(), u.password) || strings.Contains(s3.out.(*bytes.Buffer).String(), u.password) {
			t.Error("a password appears in the output or the error")
		}
	}
}

// The demo run never takes over or signs up an account that is not its own (SEC N-3).
func TestDemoNeverTakesOverAnAccount(t *testing.T) {
	ds := sampleDemo(t)
	s := demoSeeder(ds, demoTestNow)
	cases := map[string]struct {
		prepare func(f *fakeServer)
		want    string
	}{
		"owner username taken": {func(f *fakeServer) {
			f.addUser(&fakeUser{identity: "1111111111", username: "SAMPLE.OWNER", password: "Someone1234x"})
		}, "nothing was taken over"},
		"owner identity taken": {func(f *fakeServer) {
			f.addUser(&fakeUser{identity: s.accountIdentity(ownerKey).GetNumber()})
		}, "nothing was taken over"},
		"dr1 identity outside the clinic": {func(f *fakeServer) {
			f.addUser(&fakeUser{identity: s.accountIdentity("dr1").GetNumber()})
		}, "outside clinic"},
		"dr1 username taken": {func(f *fakeServer) {
			f.addUser(&fakeUser{identity: "2222222222", username: "sample.dr1", password: "Someone1234x"})
		}, "belongs to another account"},
		"dr2 medical code taken": {func(f *fakeServer) {
			f.addUser(&fakeUser{identity: "3333333333", medicalCode: medicalCode(demoTestLicense, "dr2")})
		}, "medical_code_taken"},
		"treatment types missing": {func(f *fakeServer) { f.types = nil }, "no active treatment type"},
	}
	for name, c := range cases {
		fake := newFakeServer(ds)
		fake.offerTypes(ds)
		c.prepare(fake)
		strangers := map[string]fakeUser{}
		for _, u := range fake.users {
			strangers[key(u.id)] = *u
		}
		path := filepath.Join(t.TempDir(), "demo-accounts.txt")
		_, err := fakeDemoRun(t, fake.start(t), ds, path, demoTestNow, false)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
			continue
		}
		for _, u := range fake.users {
			if before, ok := strangers[key(u.id)]; ok && (u.username != before.username || u.password != before.password || u.medicalCode != before.medicalCode || u.isDoctor != before.isDoctor || fake.members[key(u.id)]) {
				t.Errorf("%s: an existing account was changed or added to the clinic", name)
			}
		}
		if len(fake.patients) != 0 {
			t.Errorf("%s: patients were sent", name)
		}
		// The accounts file lists only accounts that really got their password.
		if content, err := os.ReadFile(path); err == nil {
			for _, u := range strangers {
				if u.username != "" && strings.Contains(strings.ToLower(string(content)), strings.ToLower(u.username)) {
					t.Errorf("%s: the accounts file lists someone else's username", name)
				}
			}
		}
	}

	// The QA dataset keeps its lenient rule: an existing account is reused (unchanged behaviour).
	qa := mustQA(t)
	fake := newFakeServer(qa)
	q := &seeder{ds: qa, license: defaultLicense, now: demoTestNow, people: people{}, out: &bytes.Buffer{}, creds: &testPassword{value: "Password1234"}}
	q.c = newClient(fake.start(t), defaultAppVersion)
	existing := fake.addUser(&fakeUser{identity: q.accountIdentity("dr1").GetNumber()})
	user, _, err := q.ensureAccount(context.Background(), qa.account("dr1"), map[string]*dentalv1.Member{})
	if err != nil || !bytes.Equal(user.GetId(), existing.id) {
		t.Errorf("QA reuse changed: %v", err)
	}
}
