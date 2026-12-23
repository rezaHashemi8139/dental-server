package main

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
)

// clinicTime is Iran's time zone (no daylight saving time since 2022): visits and
// treatments fall within working hours there.
var clinicTime = time.FixedZone("IRST", 3*3600+30*60)

const (
	day = 24 * time.Hour
	// How far back treatments go.
	treatmentHistoryDays = 730
	// How far ahead appointments go.
	appointmentHorizonDays = 60
	// Past appointments fall within this many days before today.
	pastAppointmentDays = 7
	// Working hours of the invented clinic, for visits and treatments.
	firstWorkHour = 9
	lastWorkHour  = 19
	// How many days before a first run the "birthday soon" account has its birthday.
	birthdaySoonDays = 3
	// The year of birth of the "birthday soon" account.
	birthdaySoonYear = 1988
	// The length of the long treatment note (AC-31 long content).
	longTreatmentNoteChars = 1000
)

// people maps account keys of the dataset ("owner", "dr1"...) to user ids.
type people map[string][]byte

// alertChain is one medical alert: its versions, oldest first.
type alertChain struct {
	patientKey string
	entryID    []byte
	versions   []*dentalv1.MedicalAlert
}

// records are the synced records of the dataset, built for one run.
type records struct {
	patients     []*dentalv1.Patient
	alerts       []alertChain
	treatments   []*dentalv1.Treatment
	appointments []*dentalv1.Appointment
}

// planner builds the records. Ids and choices depend only on the clinic license,
// so a later run builds the same ids; dates are relative to now.
type planner struct {
	ds      *dataset
	license string
	now     time.Time
	people  people
	// Active and inactive treatment types from the server; none means no treatments.
	activeTypes   []*dentalv1.TreatmentType
	inactiveTypes []*dentalv1.TreatmentType
}

func newPlanner(ds *dataset, license string, now time.Time, who people, types []*dentalv1.TreatmentType) *planner {
	p := &planner{ds: ds, license: license, now: now, people: who}
	for _, t := range types {
		if t.GetActive() {
			p.activeTypes = append(p.activeTypes, t)
		} else {
			p.inactiveTypes = append(p.inactiveTypes, t)
		}
	}
	return p
}

func (p *planner) build() *records {
	r := &records{}
	for i, data := range p.ds.Patients {
		patient := p.patient(data)
		r.patients = append(r.patients, patient)
		r.alerts = append(r.alerts, p.alerts(data, patient.GetId())...)
		if p.ds.isDemo() {
			// Demo datasets list every treatment and appointment (demo-content.md).
			r.treatments = append(r.treatments, p.listedTreatments(data, patient.GetId())...)
			r.appointments = append(r.appointments, p.listedAppointments(data, patient.GetId())...)
			continue
		}
		if len(p.activeTypes) > 0 {
			r.treatments = append(r.treatments, p.treatments(i, data, patient.GetId())...)
		}
		r.appointments = append(r.appointments, p.appointments(data, patient.GetId())...)
	}
	return r
}

func (p *planner) identity(data patientData) string {
	if data.IdentityKind == "foreign" {
		return passportCode(p.license, "patient/"+data.Key)
	}
	return nationalCode(p.license, "patient/"+data.Key)
}

func (p *planner) patient(data patientData) *dentalv1.Patient {
	rng := rngFor(p.license, "patient/"+data.Key)
	number := p.identity(data)
	notes := data.MedicalNotes
	if data.MedicalNotesFill > 0 {
		notes = fill(p.ds.Fillers.MedicalNotes, data.MedicalNotesFill)
	}
	// The patient's details were last changed some time in the past two years.
	updated := p.now.Add(-time.Duration(30+rng.IntN(600)) * day)
	return &dentalv1.Patient{
		Id:           patientID(number),
		Identity:     &dentalv1.PersonIdentity{Number: number},
		FirstName:    data.FirstName,
		LastName:     data.LastName,
		BirthDate:    data.BirthDate,
		Gender:       genders[data.Gender],
		Phone:        data.Phone,
		Address:      data.Address,
		MedicalNotes: notes,
		UpdatedAt:    timestamppb.New(updated),
		Email:        data.Email,
		BloodType:    bloodTypes[data.BloodType],
		Landline:     data.Landline,
		FatherName:   data.FatherName,
	}
}

// alerts builds each alert of a patient as one version, or two when it was edited
// (the second replaces the first) or removed (the second has removed = true).
func (p *planner) alerts(data patientData, patient []byte) []alertChain {
	rng := rngFor(p.license, "alerts/"+data.Key)
	recorders := []string{"dr1", "dr2", "assistant", ownerKey}
	var chains []alertChain
	for i, a := range data.Alerts {
		key := fmt.Sprintf("%s/%d", data.Key, i)
		entry := stableID(p.license, "alert", key)
		recordedAt := p.workTime(p.now.Add(-time.Duration(60+rng.IntN(540))*day), rng)
		details := a.Details
		if a.DetailsFill > 0 {
			details = fill(p.ds.Fillers.AlertDetails, a.DetailsFill)
		}
		first := &dentalv1.MedicalAlert{
			Id:         entry,
			EntryId:    entry,
			PatientId:  patient,
			Category:   alertCategories[a.Category],
			Severity:   alertSeverities[a.Severity],
			Title:      a.Title,
			Details:    details,
			RecordedAt: timestamppb.New(recordedAt),
			RecordedBy: p.people[recorders[rng.IntN(len(recorders))]],
		}
		chain := alertChain{patientKey: data.Key, entryID: entry, versions: []*dentalv1.MedicalAlert{first}}

		if a.Previous != nil || a.Removed {
			second := &dentalv1.MedicalAlert{
				Id:         stableID(p.license, "alert-version", key+"/2"),
				EntryId:    entry,
				ReplacesId: entry,
				PatientId:  patient,
				Category:   first.GetCategory(),
				Severity:   first.GetSeverity(),
				Title:      first.GetTitle(),
				Details:    first.GetDetails(),
				Removed:    a.Removed,
				RecordedAt: timestamppb.New(recordedAt.Add(time.Duration(5+rng.IntN(45)) * day)),
				RecordedBy: p.people[recorders[rng.IntN(len(recorders))]],
			}
			if a.Previous != nil {
				first.Severity = alertSeverities[a.Previous.Severity]
				first.Title = a.Previous.Title
				first.Details = a.Previous.Details
			}
			chain.versions = append(chain.versions, second)
		}
		chains = append(chains, chain)
	}
	return chains
}

// treatments spreads a patient's treatments over the past two years, performed
// by the clinic's doctors, now and then by a visiting doctor who is not a member
// here, or by nobody named. The last DeletedTreatments of them are deleted.
func (p *planner) treatments(index int, data patientData, patient []byte) []*dentalv1.Treatment {
	rng := rngFor(p.license, "treatments/"+data.Key)
	count := data.Treatments + data.DeletedTreatments
	daysAgo := make([]int, count)
	for i := range daysAgo {
		daysAgo[i] = 3 + rng.IntN(treatmentHistoryDays-3)
	}
	// Oldest first.
	slices.SortFunc(daysAgo, func(a, b int) int { return b - a })

	var list []*dentalv1.Treatment
	for i, ago := range daysAgo {
		performedAt := p.workTime(p.now.Add(-time.Duration(ago)*day), rng)
		treatmentType := p.activeTypes[rng.IntN(len(p.activeTypes))]
		// Now and then an old treatment has a type that has since been deactivated.
		if i == 0 && len(p.inactiveTypes) > 0 && index%6 == 0 {
			treatmentType = p.inactiveTypes[rng.IntN(len(p.inactiveTypes))]
		}
		performer := p.performer(rng)
		recorder := performer
		if recorder == "" || recorder == "visiting" {
			recorder = "assistant"
		}

		note := p.ds.TreatmentNotes[rng.IntN(len(p.ds.TreatmentNotes))]
		if data.LongTreatmentNote && i == 0 {
			note = fill(p.ds.Fillers.TreatmentNote, longTreatmentNoteChars)
		}
		teeth := p.teeth(treatmentType.GetName(), rng)
		if data.AllTeethTreatment && i == count-1 {
			teeth = formatTeeth(allTeeth())
		}

		updatedAt := minTime(performedAt.Add(time.Hour), p.now)
		treatment := &dentalv1.Treatment{
			Id:              stableID(p.license, "treatment", fmt.Sprintf("%s/%d", data.Key, i)),
			PatientId:       patient,
			PerformedBy:     p.people[performer],
			PerformedAt:     timestamppb.New(performedAt),
			Tooth:           teeth,
			Notes:           note,
			UpdatedAt:       timestamppb.New(updatedAt),
			RecordedBy:      p.people[recorder],
			TreatmentTypeId: treatmentType.GetId(),
		}
		if i >= data.Treatments {
			deletedAt := minTime(performedAt.Add(2*day), p.now)
			treatment.DeletedAt = timestamppb.New(deletedAt)
			treatment.UpdatedAt = timestamppb.New(deletedAt)
		}
		list = append(list, treatment)
	}
	return list
}

// performer is the account key of who performed a treatment; "" for nobody named.
func (p *planner) performer(rng *rand.Rand) string {
	switch roll := rng.IntN(100); {
	case roll < 6:
		return ""
	case roll < 14:
		return "visiting"
	default:
		return []string{ownerKey, "dr1", "dr2"}[rng.IntN(3)]
	}
}

// appointments books a patient's visits: in the past week, today, in the next two
// months, and some cancelled. Every second upcoming one (and some others) has no doctor.
func (p *planner) appointments(data patientData, patient []byte) []*dentalv1.Appointment {
	rng := rngFor(p.license, "appointments/"+data.Key)
	today := p.now.In(clinicTime)
	var list []*dentalv1.Appointment
	add := func(kind string, k int, scheduledAt time.Time, withoutDoctor, cancelled bool) {
		bookedAt := minTime(scheduledAt.Add(-time.Duration(1+rng.IntN(14))*day), p.now.Add(-time.Hour))
		doctor := ""
		if !withoutDoctor {
			doctor = []string{ownerKey, "dr1", "dr2", "dr1", "dr2"}[rng.IntN(5)]
		}
		recorder := "reception"
		if roll := rng.IntN(100); roll < 15 {
			recorder = "manager"
		} else if roll < 30 {
			recorder = ownerKey
		}
		appointment := &dentalv1.Appointment{
			Id:          stableID(p.license, "appointment", fmt.Sprintf("%s/%s/%d", data.Key, kind, k)),
			PatientId:   patient,
			DoctorId:    p.people[doctor],
			ScheduledAt: timestamppb.New(scheduledAt),
			UpdatedAt:   timestamppb.New(bookedAt),
			RecordedBy:  p.people[recorder],
		}
		if cancelled {
			cancelledAt := minTime(bookedAt.Add(day), p.now)
			appointment.DeletedAt = timestamppb.New(cancelledAt)
			appointment.UpdatedAt = timestamppb.New(cancelledAt)
		}
		list = append(list, appointment)
	}

	for k := range data.PastAppointments {
		scheduled := p.workTime(skipFriday(today.Add(-time.Duration(1+rng.IntN(pastAppointmentDays-1))*day), -1), rng)
		add("past", k, scheduled, rng.IntN(100) < 15, false)
	}
	for k := range data.TodayAppointments {
		add("today", k, p.workTime(today, rng), rng.IntN(100) < 20, false)
	}
	for k := range data.FutureAppointments {
		var ahead int
		if data.FutureAppointments > 5 {
			// Many visits (a long treatment): spread evenly over the two months.
			ahead = 2 + k*(appointmentHorizonDays-4)/data.FutureAppointments + rng.IntN(2)
		} else {
			ahead = 1 + rng.IntN(appointmentHorizonDays-1)
		}
		scheduled := p.workTime(skipFriday(today.Add(time.Duration(ahead)*day), 1), rng)
		add("future", k, scheduled, k%4 == 1, false)
	}
	for k := range data.CancelledAppointments {
		scheduled := p.workTime(skipFriday(today.Add(time.Duration(2+rng.IntN(28))*day), 1), rng)
		add("cancelled", k, scheduled, false, true)
	}
	return list
}

// workTime is a time on the same day in the clinic's working hours, on the hour or half hour.
func (p *planner) workTime(t time.Time, rng *rand.Rand) time.Time {
	t = t.In(clinicTime)
	hour := firstWorkHour + rng.IntN(lastWorkHour-firstWorkHour+1)
	minute := 30 * rng.IntN(2)
	return time.Date(t.Year(), t.Month(), t.Day(), hour, minute, 0, 0, clinicTime)
}

// skipFriday moves a day off the Iranian weekend, one day in the given direction.
func skipFriday(t time.Time, direction int) time.Time {
	if t.In(clinicTime).Weekday() == time.Friday {
		return t.Add(time.Duration(direction) * day)
	}
	return t
}

// birthDate is the account's birth date; for "birthday soon", a birthday a few
// days after now.
func birthDate(a accountData, now time.Time) string {
	if !a.BirthdaySoon {
		return a.BirthDate
	}
	soon := now.In(clinicTime).Add(birthdaySoonDays * day)
	return fmt.Sprintf("%04d-%02d-%02d", birthdaySoonYear, soon.Month(), soon.Day())
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// fill repeats a paragraph to exactly n characters, ending without a space.
func fill(paragraph string, n int) string {
	var b strings.Builder
	for utf8.RuneCountInString(b.String()) < n {
		if b.Len() > 0 {
			b.WriteString(" ")
		}
		b.WriteString(paragraph)
	}
	runes := []rune(b.String())[:n]
	if runes[n-1] == ' ' {
		runes[n-1] = '.'
	}
	return string(runes)
}
