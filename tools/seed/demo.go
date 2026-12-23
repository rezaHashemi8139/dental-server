package main

import (
	"bufio"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
)

const (
	// Listed appointments go at most this many working days ahead.
	maxWorkday = 30
	// Listed treatments go at most this many days back.
	maxDaysAgo = treatmentHistoryDays
	// Treatment.procedure is at most 200 characters.
	maxDescriptionChars = 200
	// Mobile numbers in invented data have 12 digits: no Iranian mobile has (SEC D3).
	inventedMobileDigits = 12
	// The QA clinic licenses whose codes a demo must never share (SEC D2).
	qaSecondLicense = "QASEED002"
	// Shift hours for listed treatments: the first time of the first treatment of a
	// day, on the hour or half hour, leaving room for more that day.
	morningFirstHour, morningLastHour = 9, 11
	eveningFirstHour, eveningLastHour = 16, 18
	// Same-day treatments of a patient follow each other.
	sameDayGap = 30 * time.Minute
	// One appointment in bookedByOwnerOneIn is booked by the owner, the rest by reception.
	bookedByOwnerOneIn = 5
	receptionKey       = "reception"
)

var (
	usernamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]{3,32}$`)
	timePattern     = regexp.MustCompile(`^([01][0-9]|2[0-3]):([0-5][0-9])$`)
	digitsPattern   = regexp.MustCompile(`^[0-9]*$`)
	toothPattern    = regexp.MustCompile(`^[1-4][1-8]$`)
)

// checkLicenseFitsDataset keeps demo data and QA data apart: a demo dataset only
// with a DEMO- license, the QA dataset never with one, and a dataset's computer
// name only for a demo license (SEC addendum, D-055).
func checkLicenseFitsDataset(ds *dataset, license string) error {
	demoLicense := isDemoLicense(license)
	switch {
	case ds.isDemo() && !demoLicense:
		return fmt.Errorf("a demo dataset needs a -clinic-license starting with %s", demoLicensePrefix)
	case !ds.isDemo() && demoLicense:
		return fmt.Errorf("a license starting with %s is for demo datasets only", demoLicensePrefix)
	case ds.ComputerName != "" && !demoLicense:
		return errors.New("only a demo dataset may name the computer")
	}
	return nil
}

// checkDemoDataset checks the rules of demo-content.md and SEC D1-D8 that the data
// itself can break: no edge cases, every treatment and appointment listed and
// consistent, Persian text without Latin letters, invented phone numbers.
func checkDemoDataset(ds *dataset) error {
	if strings.TrimSpace(ds.Comment) == "" {
		return errors.New("a demo dataset must say at its top that all its data is invented (SEC D7)")
	}
	if ds.AccountsFileHeader == "" || strings.ContainsAny(ds.AccountsFileHeader, "\r\n") ||
		strings.Count(ds.AccountsFileHeader, "\t") != accountsFileFields-1 {
		return fmt.Errorf("accountsFileHeader must be one line of %d tab-separated titles", accountsFileFields)
	}
	if len(ds.ComputerName) > 255 {
		return errors.New("computerName is longer than 255 characters")
	}
	if !twoDecimals(ds.Clinic.Latitude) || !twoDecimals(ds.Clinic.Longitude) {
		return errors.New("the clinic's location must have at most 2 decimals (district level, SEC N-1)")
	}
	if err := checkPhone("clinic", ds.Clinic.Phone); err != nil {
		return err
	}
	texts := map[string]string{"clinic name": ds.Clinic.Name, "clinic address": ds.Clinic.Address}
	if err := checkAccounts(ds, texts); err != nil {
		return err
	}
	doctors := map[string]bool{}
	for _, a := range ds.Accounts {
		doctors[a.Key] = a.IsDoctor
	}
	slots := map[string]string{}
	for _, p := range ds.Patients {
		if err := checkDemoPatient(ds, p, doctors, slots, texts); err != nil {
			return fmt.Errorf("patient %s: %w", p.Key, err)
		}
	}
	for what, text := range texts {
		if err := checkPersianText(text); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
	}
	return nil
}

func checkAccounts(ds *dataset, texts map[string]string) error {
	usernames := map[string]bool{}
	for _, a := range ds.Accounts {
		if !a.SignUp || !a.Member {
			return fmt.Errorf("account %s: every demo account is a member who logs in", a.Key)
		}
		if !usernamePattern.MatchString(a.Username) {
			return fmt.Errorf("account %s: the username must be 3-32 letters, digits, '.', '_' or '-'", a.Key)
		}
		if usernames[strings.ToLower(a.Username)] {
			return fmt.Errorf("account %s: the username %s is used twice", a.Key, a.Username)
		}
		usernames[strings.ToLower(a.Username)] = true
		if a.Shift != "" && a.Shift != shiftMorning && a.Shift != shiftEvening {
			return fmt.Errorf("account %s: unknown shift %q", a.Key, a.Shift)
		}
		if a.FullName == "" || a.RoleTitle == "" || a.DesktopRole == "" {
			return fmt.Errorf("account %s: fullName, roleTitle and desktopRole are needed for the accounts file", a.Key)
		}
		if err := checkPhone("account "+a.Key, a.Phone); err != nil {
			return err
		}
		if err := checkEmail("account "+a.Key, a.Email); err != nil {
			return err
		}
		for what, text := range map[string]string{"full name": a.FullName, "role title": a.RoleTitle, "desktop role": a.DesktopRole} {
			if strings.ContainsAny(text, "\t\r\n") {
				return fmt.Errorf("account %s: the %s cannot hold a tab or a line break (accounts file)", a.Key, what)
			}
			texts["account "+a.Key+" "+what] = text
		}
	}
	return nil
}

func checkDemoPatient(ds *dataset, p patientData, doctors map[string]bool, slots, texts map[string]string) error {
	switch {
	case p.IdentityKind == "foreign":
		return errors.New("no foreign patients in a demo (SEC D5)")
	case p.Treatments > 0 || p.DeletedTreatments > 0 || p.AllTeethTreatment || p.LongTreatmentNote ||
		p.PastAppointments > 0 || p.TodayAppointments > 0 || p.FutureAppointments > 0 || p.CancelledAppointments > 0 ||
		p.MedicalNotesFill > 0:
		return errors.New("a demo dataset lists treatments and appointments and has no generated edge cases")
	}
	for _, phone := range []string{p.Phone, p.Landline} {
		if err := checkPhone("phone", phone); err != nil {
			return err
		}
	}
	if err := checkEmail("email", p.Email); err != nil {
		return err
	}
	for what, text := range map[string]string{"first name": p.FirstName, "last name": p.LastName,
		"father's name": p.FatherName, "address": p.Address, "medical notes": p.MedicalNotes} {
		texts["patient "+p.Key+" "+what] = text
	}
	for i, a := range p.Alerts {
		if a.DetailsFill > 0 || a.Previous != nil || a.Removed {
			return fmt.Errorf("alert %d: demo alerts have one version and no generated details", i)
		}
		texts[fmt.Sprintf("patient %s alert %d title", p.Key, i)] = a.Title
		texts[fmt.Sprintf("patient %s alert %d details", p.Key, i)] = a.Details
	}
	for i, t := range p.TreatmentList {
		if err := checkListedTreatment(t, doctors); err != nil {
			return fmt.Errorf("treatment %d: %w", i, err)
		}
		texts[fmt.Sprintf("patient %s treatment %d type", p.Key, i)] = t.Type
		texts[fmt.Sprintf("patient %s treatment %d description", p.Key, i)] = t.Description
	}
	for i, a := range p.AppointmentList {
		if err := checkListedAppointment(ds, p.Key, a, doctors, slots); err != nil {
			return fmt.Errorf("appointment %d: %w", i, err)
		}
	}
	return nil
}

func checkListedTreatment(t treatmentData, doctors map[string]bool) error {
	switch {
	case t.DaysAgo < 1 || t.DaysAgo > maxDaysAgo:
		return fmt.Errorf("daysAgo must be 1-%d", maxDaysAgo)
	case t.Type == "":
		return errors.New("no treatment type")
	case !doctors[t.Doctor]:
		return fmt.Errorf("%q is not a doctor of the dataset", t.Doctor)
	case utf8.RuneCountInString(t.Description) > maxDescriptionChars:
		return fmt.Errorf("the description is longer than %d characters", maxDescriptionChars)
	}
	return checkTeeth(t.Teeth)
}

// checkTeeth accepts FDI codes of permanent teeth, sorted, each once, as the desktop writes them.
func checkTeeth(teeth string) error {
	if teeth == "" {
		return nil
	}
	codes := strings.Split(teeth, ",")
	for _, code := range codes {
		if !toothPattern.MatchString(code) {
			return fmt.Errorf("%q is not an FDI code of a permanent tooth", code)
		}
	}
	if !slices.IsSorted(codes) || len(slices.Compact(slices.Clone(codes))) != len(codes) {
		return errors.New("teeth must be sorted, each once")
	}
	return nil
}

func checkListedAppointment(ds *dataset, patientKey string, a appointmentData, doctors map[string]bool, slots map[string]string) error {
	switch {
	case a.Workday < 0 || a.Workday > maxWorkday:
		return fmt.Errorf("workday must be 0-%d", maxWorkday)
	case !timePattern.MatchString(a.Time):
		return errors.New(`time must be "HH:MM"`)
	case !doctors[a.Doctor]:
		return fmt.Errorf("%q is not a doctor of the dataset", a.Doctor)
	case a.BookedBy != "" && ds.account(a.BookedBy).Key == "":
		return fmt.Errorf("bookedBy %q is not an account of the dataset", a.BookedBy)
	}
	doctorSlot := fmt.Sprintf("doctor %s/%d/%s", a.Doctor, a.Workday, a.Time)
	patientSlot := fmt.Sprintf("patient %s/%d/%s", patientKey, a.Workday, a.Time)
	for _, slot := range []string{doctorSlot, patientSlot} {
		if other, taken := slots[slot]; taken {
			return fmt.Errorf("two appointments at the same time (%s, also patient %s)", slot, other)
		}
		slots[slot] = patientKey
	}
	return nil
}

// checkPhone: digits only; a mobile-looking number (09...) has 12 digits, which no
// real Iranian mobile has (SEC D3).
func checkPhone(what, phone string) error {
	if !digitsPattern.MatchString(phone) {
		return fmt.Errorf("%s: the phone number %q must be digits only", what, phone)
	}
	if strings.HasPrefix(phone, "09") && len(phone) != inventedMobileDigits {
		return fmt.Errorf("%s: the mobile number %q could be a real one; use the 12-digit 0900 form (SEC D3)", what, phone)
	}
	return nil
}

// checkEmail: empty, or on a domain reserved for examples (SEC D6).
func checkEmail(what, email string) error {
	if email == "" || strings.HasSuffix(email, "@example.com") || strings.HasSuffix(email, "@example.org") {
		return nil
	}
	return fmt.Errorf("%s: e-mail addresses must be empty or on example.com / example.org (SEC D6)", what)
}

// checkPersianText: demo text has no Latin letters, no markup and no Arabic forms
// of yeh and kaf (demo-content.md section 1).
func checkPersianText(text string) error {
	for _, r := range text {
		switch {
		case r < utf8.RuneSelf && unicode.IsLetter(r):
			return fmt.Errorf("Latin letter %q in %q", r, text)
		case r == '<' || r == '>':
			return fmt.Errorf("markup character in %q", text)
		case r == '\u064A' || r == '\u0643':
			return fmt.Errorf("Arabic letter %q in %q (use the Persian one)", r, text)
		}
	}
	return nil
}

func twoDecimals(v float64) bool {
	scaled := v * 100
	return math.Abs(scaled-math.Round(scaled)) < 1e-6
}

// demoCodes are the values of a demo run that must be unique on the server: per
// account the username, identity code and medical code, per patient the identity code.
type demoCodes struct {
	// value (lower case) -> what it is, e.g. "username of dr1".
	values map[string]string
}

// collectCodes lists a run's usernames, identity codes and medical codes, and
// fails when two of them are the same.
func (s *seeder) collectCodes() (*demoCodes, error) {
	c := &demoCodes{values: map[string]string{}}
	add := func(value, what string) error {
		value = strings.ToLower(value)
		if other, twice := c.values[value]; twice {
			return fmt.Errorf("the %s equals the %s", what, other)
		}
		c.values[value] = what
		return nil
	}
	for _, a := range s.ds.Accounts {
		if err := add(s.accountIdentity(a.Key).GetNumber(), "identity code of account "+a.Key); err != nil {
			return nil, err
		}
		if a.SignUp {
			if err := add(s.username(a.Key), "username of account "+a.Key); err != nil {
				return nil, err
			}
		}
		if a.IsDoctor {
			if err := add(medicalCode(s.license, a.Key), "medical code of account "+a.Key); err != nil {
				return nil, err
			}
		}
	}
	p := &planner{ds: s.ds, license: s.license}
	for _, data := range s.ds.Patients {
		if err := add(p.identity(data), "identity code of patient "+data.Key); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// checkDemoCodes checks a demo run's generated codes: national codes fail the
// check digit (SEC D1), medical codes are plain 6 digits (D4), everything is unique,
// and nothing equals a code, username or medical code of the QA clinics
// QA-SEED-001 and QASEED002 as this tool builds them (D2).
func (s *seeder) checkDemoCodes() error {
	codes, err := s.collectCodes()
	if err != nil {
		return err
	}
	for value, what := range codes.values {
		if strings.HasPrefix(what, "identity code") && (len(value) != 10 || isValidNationalCode(value)) {
			return fmt.Errorf("the %s is not an invalid 10-digit national code", what)
		}
		if strings.HasPrefix(what, "medical code") && (len(value) != 6 || !digitsPattern.MatchString(value)) {
			return fmt.Errorf("the %s is not 6 plain digits", what)
		}
	}
	qa, err := loadDataset("")
	if err != nil {
		return err
	}
	for _, license := range []string{defaultLicense, qaSecondLicense} {
		other := &seeder{ds: qa, license: license}
		qaCodes, err := other.collectCodes()
		if err != nil {
			return err
		}
		if err := overlap(codes, qaCodes, license); err != nil {
			return err
		}
	}
	return nil
}

func overlap(demo, qa *demoCodes, qaLicense string) error {
	for value, what := range demo.values {
		if other, same := qa.values[value]; same {
			return fmt.Errorf("the %s equals the %s of the QA clinic %s (SEC D2)", what, other, qaLicense)
		}
	}
	return nil
}

// readTakenList reads the usernames, medical codes and identity codes that are
// already on the server, one per line (blank lines and lines starting with # are
// skipped), e.g. from the DBA's read-only query. It holds no password, but it does
// hold personal data (every identity code on the server, the client's own people
// included): keep it under D:\work\dental\.backups, never print it, and delete it
// after the run (SEC N-4).
func readTakenList(path string) (map[string]bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("-taken-list: %w", err)
	}
	defer file.Close()
	taken := map[string]bool{}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		value := strings.TrimSpace(strings.TrimPrefix(scanner.Text(), utf8BOM))
		if value == "" || strings.HasPrefix(value, "#") {
			continue
		}
		taken[strings.ToLower(value)] = true
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("-taken-list: %w", err)
	}
	return taken, nil
}

// checkTaken stops on any username, medical code or identity code of the run that
// is already on the server (SEC N-3): the run would otherwise fail half way, or
// link an existing person's records into the demo clinic.
func (s *seeder) checkTaken(taken map[string]bool) error {
	codes, err := s.collectCodes()
	if err != nil {
		return err
	}
	var conflicts []string
	for value, what := range codes.values {
		if taken[value] {
			conflicts = append(conflicts, what)
		}
	}
	if len(conflicts) > 0 {
		slices.Sort(conflicts)
		return fmt.Errorf("already on the server, so nothing was changed: %s", strings.Join(conflicts, "; "))
	}
	return nil
}

// treatmentTypeNames are the treatment types a demo dataset names, in first-use order.
func treatmentTypeNames(ds *dataset) []string {
	var names []string
	for _, p := range ds.Patients {
		for _, t := range p.TreatmentList {
			if !slices.Contains(names, t.Type) {
				names = append(names, t.Type)
			}
		}
	}
	return names
}

// missingTypeNames are the dataset's treatment types the server has not as active types.
func missingTypeNames(ds *dataset, types []*dentalv1.TreatmentType) []string {
	var missing []string
	for _, name := range treatmentTypeNames(ds) {
		found := slices.ContainsFunc(types, func(t *dentalv1.TreatmentType) bool { return t.GetActive() && t.GetName() == name })
		if !found {
			missing = append(missing, name)
		}
	}
	return missing
}

// listedTreatments builds a patient's listed treatments: on the given day (a
// Friday moves to the Thursday before), in the doctor's shift, same-day ones one
// after the other, performed and recorded by the doctor.
func (p *planner) listedTreatments(data patientData, patient []byte) []*dentalv1.Treatment {
	rng := rngFor(p.license, "treatments/"+data.Key)
	next := map[string]time.Time{}
	var list []*dentalv1.Treatment
	for i, t := range data.TreatmentList {
		treatmentType := p.activeTypeNamed(t.Type)
		if treatmentType == nil {
			continue
		}
		date := skipFriday(p.now.In(clinicTime).AddDate(0, 0, -t.DaysAgo), -1)
		day := date.Format(time.DateOnly)
		performedAt, seen := next[day]
		if !seen {
			performedAt = shiftTime(date, p.ds.account(t.Doctor).Shift, rng)
		}
		next[day] = performedAt.Add(sameDayGap)
		list = append(list, &dentalv1.Treatment{
			Id:              stableID(p.license, "treatment", fmt.Sprintf("%s/%d", data.Key, i)),
			PatientId:       patient,
			PerformedBy:     p.people[t.Doctor],
			PerformedAt:     timestamppb.New(performedAt),
			Tooth:           t.Teeth,
			Procedure:       t.Description,
			UpdatedAt:       timestamppb.New(minTime(performedAt.Add(time.Hour), p.now)),
			RecordedBy:      p.people[t.Doctor],
			TreatmentTypeId: treatmentType.GetId(),
		})
	}
	return list
}

func (p *planner) activeTypeNamed(name string) *dentalv1.TreatmentType {
	for _, t := range p.activeTypes {
		if t.GetName() == name {
			return t
		}
	}
	return nil
}

// shiftTime is a time on the day within a shift, on the hour or half hour.
func shiftTime(date time.Time, shift string, rng *rand.Rand) time.Time {
	if shift == "" {
		shift = []string{shiftMorning, shiftEvening}[rng.IntN(2)]
	}
	first, last := morningFirstHour, morningLastHour
	if shift == shiftEvening {
		first, last = eveningFirstHour, eveningLastHour
	}
	hour := first + rng.IntN(last-first+1)
	minute := 30 * rng.IntN(2)
	return time.Date(date.Year(), date.Month(), date.Day(), hour, minute, 0, 0, clinicTime)
}

// listedAppointments builds a patient's listed appointments, on working days
// counted from the day of the run, booked 1-14 days before (never after now).
func (p *planner) listedAppointments(data patientData, patient []byte) []*dentalv1.Appointment {
	rng := rngFor(p.license, "appointments/"+data.Key)
	today := p.now.In(clinicTime)
	var list []*dentalv1.Appointment
	for k, a := range data.AppointmentList {
		date := workday(today, a.Workday)
		hour, _ := strconv.Atoi(a.Time[:2])
		minute, _ := strconv.Atoi(a.Time[3:])
		scheduledAt := time.Date(date.Year(), date.Month(), date.Day(), hour, minute, 0, 0, clinicTime)
		bookedAt := minTime(scheduledAt.Add(-time.Duration(1+rng.IntN(14))*day), p.now.Add(-time.Hour))
		booker := a.BookedBy
		ownerBooks := rng.IntN(bookedByOwnerOneIn) == 0
		if booker == "" {
			booker = receptionKey
			if ownerBooks || p.ds.account(receptionKey).Key == "" {
				booker = ownerKey
			}
		}
		list = append(list, &dentalv1.Appointment{
			Id:          stableID(p.license, "appointment", fmt.Sprintf("%s/list/%d", data.Key, k)),
			PatientId:   patient,
			DoctorId:    p.people[a.Doctor],
			ScheduledAt: timestamppb.New(scheduledAt),
			UpdatedAt:   timestamppb.New(bookedAt),
			RecordedBy:  p.people[booker],
		})
	}
	return list
}

// workday is the n-th working day after today (0 for today itself), Fridays skipped.
func workday(today time.Time, n int) time.Time {
	date := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, clinicTime)
	for counted := 0; counted < n; {
		date = date.AddDate(0, 0, 1)
		if date.Weekday() != time.Friday {
			counted++
		}
	}
	return date
}

// appointmentsToMove compares the listed appointments, planned for today, with the
// server's copies and returns those to send again: moved to their planned time,
// with their planned doctor, and brought back if they were cancelled. Appointments
// not on the server are counted, not created; others (booked on a desktop) are
// never touched.
func appointmentsToMove(planned []*dentalv1.Appointment, onServer map[string]*dentalv1.Appointment, now time.Time) (moves []*dentalv1.Appointment, inPlace, absent int) {
	for _, want := range planned {
		have, ok := onServer[key(want.GetId())]
		if !ok {
			absent++
			continue
		}
		if have.GetDeletedAt() == nil && have.GetScheduledAt().AsTime().Equal(want.GetScheduledAt().AsTime()) &&
			key(have.GetDoctorId()) == key(want.GetDoctorId()) && key(have.GetPatientId()) == key(want.GetPatientId()) {
			inPlace++
			continue
		}
		moves = append(moves, &dentalv1.Appointment{
			Id:          want.GetId(),
			PatientId:   want.GetPatientId(),
			DoctorId:    want.GetDoctorId(),
			ScheduledAt: want.GetScheduledAt(),
			// The latest change wins: this one is newer than any before it.
			UpdatedAt:  timestamppb.New(now),
			RecordedBy: want.GetRecordedBy(),
		})
	}
	return moves, inPlace, absent
}
