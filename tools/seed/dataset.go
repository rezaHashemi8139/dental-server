package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"

	dentalv1 "dental-server/gen/dental/v1"
)

// datasetJSON is the invented test data: the clinic, its accounts and patients.
// Names and texts are Persian product content, kept out of the Go code.
//
//go:embed dataset.json
var datasetJSON []byte

// ownerKey is the account that registers the clinic and owns it.
const ownerKey = "owner"

// Dataset kinds. The QA dataset (embedded, the default) holds edge cases and random
// treatments and appointments; a demo dataset (a file kept outside every repository,
// SEC D8) holds only ordinary data, with every treatment and appointment listed.
const (
	datasetKindQA   = ""
	datasetKindDemo = "demo"
)

type dataset struct {
	Comment string `json:"comment"`
	// datasetKindQA or datasetKindDemo.
	Kind string `json:"kind"`
	// The seed installation's computer name (shown on treatments and alert
	// versions); demo licenses only. Empty for seedHostname.
	ComputerName string `json:"computerName"`
	// The first line of the demo accounts file (column titles, product content).
	AccountsFileHeader string        `json:"accountsFileHeader"`
	Clinic             clinicData    `json:"clinic"`
	Accounts           []accountData `json:"accounts"`
	Fillers            fillers       `json:"fillers"`
	TreatmentNotes     []string      `json:"treatmentNotes"`
	ToothRules         []toothRule   `json:"toothRules"`
	Patients           []patientData `json:"patients"`
}

func (ds *dataset) isDemo() bool { return ds.Kind == datasetKindDemo }

type clinicData struct {
	Name         string  `json:"name"`
	Phone        string  `json:"phone"`
	ProvinceName string  `json:"provinceName"`
	CityName     string  `json:"cityName"`
	Address      string  `json:"address"`
	PostalCode   string  `json:"postalCode"`
	Latitude     float64 `json:"latitude"`
	Longitude    float64 `json:"longitude"`
}

type accountData struct {
	Key      string `json:"key"`
	FullName string `json:"fullName"`
	Phone    string `json:"phone"`
	Email    string `json:"email"`
	// Gregorian "YYYY-MM-DD", or empty.
	BirthDate string `json:"birthDate"`
	// The birthday falls a few days after the first run, for the home page's birthdays.
	BirthdaySoon bool `json:"birthdaySoon"`
	IsDoctor     bool `json:"isDoctor"`
	IsAdmin      bool `json:"isAdmin"`
	// A member of the clinic. A non-member is an account the clinic only knows.
	Member bool `json:"member"`
	// Gets a username and the test password, so it can log in.
	SignUp bool `json:"signUp"`
	// The role to give on the desktop app (documentation only: roles are local).
	DesktopRole string `json:"desktopRole"`
	// The login name. Empty for "<license>.<key>" (the QA dataset); a demo dataset
	// names every one.
	Username string `json:"username"`
	// The person's job, for the demo accounts file.
	RoleTitle string `json:"roleTitle"`
	// A doctor's working hours for listed treatments: shiftMorning, shiftEvening, or
	// empty for either.
	Shift string `json:"shift"`
}

// Working shifts of the invented clinic (accountData.Shift).
const (
	shiftMorning = "morning"
	shiftEvening = "evening"
)

// treatmentData is one treatment listed in a demo dataset.
type treatmentData struct {
	// Days before the run; a Friday moves to the Thursday before.
	DaysAgo int `json:"daysAgo"`
	// The exact name of an active treatment type on the server.
	Type string `json:"type"`
	// FDI codes, sorted and comma-separated, or empty.
	Teeth string `json:"teeth"`
	// Treatment.procedure (the "description" of the desktop's treatment form), or empty.
	Description string `json:"description"`
	// The account key of the doctor who performed and recorded it.
	Doctor string `json:"doctor"`
}

// appointmentData is one appointment listed in a demo dataset.
type appointmentData struct {
	// 0 for the day of the run, 1-maxWorkday for the next working days (Fridays skipped).
	Workday int `json:"workday"`
	// "HH:MM", Iran time.
	Time string `json:"time"`
	// The account key of the doctor.
	Doctor string `json:"doctor"`
	// The account key of who booked it; empty for the receptionist, now and then the owner.
	BookedBy string `json:"bookedBy"`
}

// fillers are paragraphs repeated to reach an exact length (long-content tests).
type fillers struct {
	AlertDetails  string `json:"alertDetails"`
	MedicalNotes  string `json:"medicalNotes"`
	TreatmentNote string `json:"treatmentNote"`
}

// toothRule picks plausible teeth for a treatment type whose name contains a keyword.
type toothRule struct {
	Pattern  string   `json:"pattern"`
	Keywords []string `json:"keywords"`
}

type alertData struct {
	Category string `json:"category"`
	Severity string `json:"severity"`
	Title    string `json:"title"`
	Details  string `json:"details"`
	// When set, Details is the filler repeated to exactly this many characters.
	DetailsFill int `json:"detailsFill"`
	// When set, the alert was edited: this was its first version.
	Previous *alertVersionData `json:"previous"`
	// When set, the alert was removed after it was recorded.
	Removed bool `json:"removed"`
}

type alertVersionData struct {
	Severity string `json:"severity"`
	Title    string `json:"title"`
	Details  string `json:"details"`
}

type patientData struct {
	Key     string `json:"key"`
	Purpose string `json:"purpose"`
	// "national" (default) or "foreign" (a passport-style code).
	IdentityKind     string      `json:"identityKind"`
	FirstName        string      `json:"firstName"`
	LastName         string      `json:"lastName"`
	FatherName       string      `json:"fatherName"`
	BirthDate        string      `json:"birthDate"`
	Gender           string      `json:"gender"`
	BloodType        string      `json:"bloodType"`
	Phone            string      `json:"phone"`
	Landline         string      `json:"landline"`
	Email            string      `json:"email"`
	Address          string      `json:"address"`
	MedicalNotes     string      `json:"medicalNotes"`
	MedicalNotesFill int         `json:"medicalNotesFill"`
	Alerts           []alertData `json:"alerts"`
	Treatments       int         `json:"treatments"`
	// Extra treatments, recorded and then deleted.
	DeletedTreatments     int  `json:"deletedTreatments"`
	AllTeethTreatment     bool `json:"allTeethTreatment"`
	LongTreatmentNote     bool `json:"longTreatmentNote"`
	PastAppointments      int  `json:"pastAppointments"`
	TodayAppointments     int  `json:"todayAppointments"`
	FutureAppointments    int  `json:"futureAppointments"`
	CancelledAppointments int  `json:"cancelledAppointments"`
	// Demo datasets: every treatment and appointment, instead of the counts above.
	TreatmentList   []treatmentData   `json:"treatmentList"`
	AppointmentList []appointmentData `json:"appointmentList"`
}

var genders = map[string]dentalv1.Gender{
	"":       dentalv1.Gender_GENDER_UNSPECIFIED,
	"male":   dentalv1.Gender_GENDER_MALE,
	"female": dentalv1.Gender_GENDER_FEMALE,
}

var bloodTypes = map[string]dentalv1.BloodType{
	"":    dentalv1.BloodType_BLOOD_TYPE_UNSPECIFIED,
	"A+":  dentalv1.BloodType_BLOOD_TYPE_A_POSITIVE,
	"A-":  dentalv1.BloodType_BLOOD_TYPE_A_NEGATIVE,
	"B+":  dentalv1.BloodType_BLOOD_TYPE_B_POSITIVE,
	"B-":  dentalv1.BloodType_BLOOD_TYPE_B_NEGATIVE,
	"AB+": dentalv1.BloodType_BLOOD_TYPE_AB_POSITIVE,
	"AB-": dentalv1.BloodType_BLOOD_TYPE_AB_NEGATIVE,
	"O+":  dentalv1.BloodType_BLOOD_TYPE_O_POSITIVE,
	"O-":  dentalv1.BloodType_BLOOD_TYPE_O_NEGATIVE,
}

var alertCategories = map[string]dentalv1.MedicalAlertCategory{
	"allergy":    dentalv1.MedicalAlertCategory_MEDICAL_ALERT_CATEGORY_ALLERGY,
	"medication": dentalv1.MedicalAlertCategory_MEDICAL_ALERT_CATEGORY_MEDICATION,
	"condition":  dentalv1.MedicalAlertCategory_MEDICAL_ALERT_CATEGORY_CONDITION,
	"note":       dentalv1.MedicalAlertCategory_MEDICAL_ALERT_CATEGORY_NOTE,
}

var alertSeverities = map[string]dentalv1.MedicalAlertSeverity{
	"info":     dentalv1.MedicalAlertSeverity_MEDICAL_ALERT_SEVERITY_INFO,
	"warning":  dentalv1.MedicalAlertSeverity_MEDICAL_ALERT_SEVERITY_WARNING,
	"critical": dentalv1.MedicalAlertSeverity_MEDICAL_ALERT_SEVERITY_CRITICAL,
}

// loadDataset reads the dataset (the embedded QA dataset when path is empty, else
// the file at path) and checks what the protos cannot: unknown fields, unique
// keys, known enum names and the accounts the seed needs; for a demo dataset also
// the rules of checkDemoDataset.
func loadDataset(path string) (*dataset, error) {
	data, name := datasetJSON, "dataset.json"
	if path != "" {
		var err error
		if data, err = os.ReadFile(path); err != nil {
			return nil, fmt.Errorf("-dataset: %w", err)
		}
		name = path
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var ds dataset
	if err := decoder.Decode(&ds); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if ds.Kind != datasetKindQA && ds.Kind != datasetKindDemo {
		return nil, fmt.Errorf("%s: unknown kind %q", name, ds.Kind)
	}

	accounts := map[string]bool{}
	for _, a := range ds.Accounts {
		if accounts[a.Key] {
			return nil, fmt.Errorf("%s: account %q appears twice", name, a.Key)
		}
		accounts[a.Key] = true
	}
	required := []string{ownerKey, "dr1", "dr2", "reception", "assistant", "manager", "visiting"}
	if ds.isDemo() {
		// The owner registers the clinic; the others record the alerts (planner.alerts).
		required = []string{ownerKey, "dr1", "dr2", "assistant"}
	}
	for _, key := range required {
		if !accounts[key] {
			return nil, fmt.Errorf("%s: account %q is missing", name, key)
		}
	}

	patients := map[string]bool{}
	for _, p := range ds.Patients {
		if patients[p.Key] {
			return nil, fmt.Errorf("%s: patient %q appears twice", name, p.Key)
		}
		patients[p.Key] = true
		if err := checkPatientNames(p); err != nil {
			return nil, err
		}
	}
	if ds.isDemo() {
		if err := checkDemoDataset(&ds); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		return &ds, nil
	}
	if len(ds.TreatmentNotes) == 0 {
		return nil, fmt.Errorf("%s: treatmentNotes is empty", name)
	}
	return &ds, nil
}

func checkPatientNames(p patientData) error {
	if _, ok := genders[p.Gender]; !ok {
		return fmt.Errorf("dataset.json: patient %s: unknown gender %q", p.Key, p.Gender)
	}
	if _, ok := bloodTypes[p.BloodType]; !ok {
		return fmt.Errorf("dataset.json: patient %s: unknown blood type %q", p.Key, p.BloodType)
	}
	if p.IdentityKind != "" && p.IdentityKind != "national" && p.IdentityKind != "foreign" {
		return fmt.Errorf("dataset.json: patient %s: unknown identity kind %q", p.Key, p.IdentityKind)
	}
	for i, a := range p.Alerts {
		if _, ok := alertCategories[a.Category]; !ok {
			return fmt.Errorf("dataset.json: patient %s alert %d: unknown category %q", p.Key, i, a.Category)
		}
		severities := []string{a.Severity}
		if a.Previous != nil {
			severities = append(severities, a.Previous.Severity)
		}
		for _, s := range severities {
			if _, ok := alertSeverities[s]; !ok {
				return fmt.Errorf("dataset.json: patient %s alert %d: unknown severity %q", p.Key, i, s)
			}
		}
		if a.Previous != nil && a.Removed {
			return fmt.Errorf("dataset.json: patient %s alert %d: an alert is either edited or removed", p.Key, i)
		}
	}
	return nil
}

func (ds *dataset) account(key string) accountData {
	for _, a := range ds.Accounts {
		if a.Key == key {
			return a
		}
	}
	return accountData{}
}
