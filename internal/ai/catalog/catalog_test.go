package catalog

import (
	"strings"
	"testing"
)

const today = "2026-12-23"

func TestVersion1(t *testing.T) {
	c := All[1]
	if c == nil || len(c.Tools) != 10 || c.SystemPrompt == "" || c.ErrorCodes["failed"] == "" {
		t.Fatalf("version 1 = %+v", c)
	}
	var writes []string
	for _, tool := range c.Tools {
		if tool.Writes {
			writes = append(writes, tool.Name)
		}
		// Results are never described to the model, so nothing there may leak into the arguments' schema.
		if strings.Contains(string(tool.Parameters), "format") {
			t.Errorf("%s: a result-only rule in the parameters", tool.Name)
		}
	}
	if got := strings.Join(writes, " "); got != "create_appointment update_appointment cancel_appointment" {
		t.Errorf("writing tools: %s", got)
	}
	if c.Find("create_appointment") == nil || c.Find("drop_table") != nil {
		t.Error("Find is wrong")
	}
	if c.ErrorText("slot_taken") == c.ErrorText("failed") || c.ErrorText("Ali Rezaei") != c.ErrorText("failed") {
		t.Error("ErrorText passes on an unknown code, or misses a known one")
	}
}

func TestArguments(t *testing.T) {
	for _, test := range []struct {
		tool, text string
		ok         bool
	}{
		{"search_patients", `{"name":"علی رضایی","honorific":"mr"}`, true},
		{"search_patients", `{"fileNumber":12}`, true},
		{"search_patients", `{"fileNumber":12.5}`, false},
		{"search_patients", `{"fileNumber":100000000}`, false},
		{"search_patients", `{"fileNumber":"12"}`, false},
		{"search_patients", `{"name":"۰۹۱۲۱۲۳۴۵۶۷"}`, false},
		{"search_patients", `{"name":"a"}`, false},
		{"search_patients", `{"name":"` + strings.Repeat("ع", 61) + `"}`, false},
		{"search_patients", `{"name":"Ali","national_code":"1"}`, false},
		{"search_patients", `{"name":null}`, false},
		{"search_patients", `[]`, false},
		{"search_patients", ``, false},
		{"search_patients", `{} {}`, false},
		{"create_appointment", `{"patient":"p_x7q2mk9a4b","date":{"relativeDays":1},"time":"16:30"}`, true},
		{"create_appointment", `{"patient":"p_x7q2mk9a4b","date":{"weekday":"monday","which":"coming"},"time":"16:30","noDoctor":true}`, true},
		{"create_appointment", `{"patient":"p_x7q2mk9a4b","date":"tomorrow","time":"16:30"}`, false},
		{"create_appointment", `{"patient":"p_x7q2mk9a4b","date":{"relativeDays":1},"time":"24:00"}`, false},
		{"create_appointment", `{"patient":"p_x7q2mk9a4b","date":{"relativeDays":1}}`, false},
		{"create_appointment", `{"patient":"Ali","date":{"relativeDays":1},"time":"16:30"}`, false},
		{"choose_patient", `{"candidates":["p_x7q2mk9a4b"]}`, false},
	} {
		if _, ok := All[1].Find(test.tool).Arguments(test.text); ok != test.ok {
			t.Errorf("%s(%s) accepted = %v", test.tool, test.text, ok)
		}
	}
}

func TestResults(t *testing.T) {
	for _, test := range []struct {
		tool, text string
		ok         bool
	}{
		{"search_patients", `{"matches":1,"candidates":[{"handle":"p_x7q2mk9a4b","match":"exact"}],"tooMany":false}`, true},
		{"search_patients", `{"matches":0,"candidates":[],"tooMany":false}`, true},
		// A patient field, in whatever place.
		{"search_patients", `{"matches":0,"candidates":[],"tooMany":false,"national_code":"0012345678"}`, false},
		{"search_patients", `{"matches":1,"candidates":[{"handle":"p_x7q2mk9a4b","match":"exact","name":"Ali"}],"tooMany":false}`, false},
		{"search_patients", `{"matches":1,"candidates":[{"handle":"p_9121234567","match":"exact"}],"tooMany":false}`, false},
		{"search_patients", `{"matches":1,"candidates":[{"handle":"p_alirezaeii","match":"exact"}],"tooMany":false}`, false},
		{"search_patients", `{"matches":9121234567,"candidates":[],"tooMany":false}`, false},
		{"list_patient_appointments", `{"appointments":[{"appointment":"a_x7q2mk9a4b","date":"2026-12-30","time":"09:00","doctor":null,"status":"scheduled"}]}`, true},
		{"check_time", `{"status":"free","date":"2026-12-30","time":"09:00","doctorBusy":false,"patientBusy":false,"patientBookedThatDay":false,"closedDay":false}`, true},
		// A birth date, and a day that does not exist.
		{"check_time", `{"status":"free","date":"1984-05-02","time":"09:00","doctorBusy":false,"patientBusy":false,"patientBookedThatDay":false,"closedDay":false}`, false},
		{"check_time", `{"status":"free","date":"2027-02-30","time":"09:00","doctorBusy":false,"patientBusy":false,"patientBookedThatDay":false,"closedDay":false}`, false},
		{"create_appointment", `{"status":"booked","appointment":"a_x7q2mk9a4b","date":"2026-12-30","time":"09:00","conflict":false}`, true},
		{"create_appointment", `{"status":"moved","appointment":"a_x7q2mk9a4b","date":"2026-12-30","time":"09:00","conflict":false}`, false},
		{"choose_patient", `{"handle":"p_x7q2mk9a4b","booking":{"status":"booked","appointment":"a_x7q2mk9a4b","date":"2026-12-30","time":"09:00","conflict":true}}`, true},
		{"cancel_appointment", `{"status":"cancelled"}`, true},
		{"get_patient_details", `{"shown":true}`, true},
	} {
		if _, ok := All[1].Find(test.tool).Result(test.text, today); ok != test.ok {
			t.Errorf("%s = %s accepted = %v", test.tool, test.text, ok)
		}
	}
}

// Only the value that was checked goes on: a repeated field cannot carry something past the check.
func TestResultIsRewritten(t *testing.T) {
	got, ok := All[1].Find("cancel_appointment").Result(`{"status":"Ali Rezaei", "status":"cancelled"}`, today)
	if !ok || got != `{"status":"cancelled"}` {
		t.Errorf("result = %q, %v", got, ok)
	}
}

func TestLooseSchemasAreRefused(t *testing.T) {
	for _, text := range []string{
		`{"type":"string","pattern":"x"}`,
		`{"type":"object","properties":{}}`,
		`{"type":"object","additionalProperties":true}`,
		`{"type":"object","additionalProperties":false,"properties":{"a":{"type":"string"}}}`,
		`{"type":"object","additionalProperties":false,"properties":{"a":{"type":"integer","minimum":1}}}`,
		`{"type":"object","additionalProperties":false,"properties":{"a":{"type":"array","items":{"type":"boolean"}}}}`,
		`{"type":"object","additionalProperties":false,"properties":{"a":{"type":"number"}}}`,
		`{"type":"object","additionalProperties":false,"properties":{"a":{}}}`,
		`{"type":"object","additionalProperties":false,"required":["a"]}`,
		`{"type":"object","additionalProperties":false,"anyOf":[]}`,
	} {
		if _, err := parseSchema([]byte(text)); err == nil {
			t.Errorf("accepted %s", text)
		}
	}
}
