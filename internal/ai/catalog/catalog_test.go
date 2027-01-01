package catalog

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"slices"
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

// Desktop builds in use were written for it.
func TestPublishedVersionIsUnchanged(t *testing.T) {
	data, err := files.ReadFile("v1.json")
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	if got := fmt.Sprintf("%x", sha256.Sum256(data)); got != "d41b60a6737f11b91beb9b387b80d5ea77a9f219f81bad0fdfa6a6fa51353c4f" {
		t.Errorf("version 1 changed: %s", got)
	}
}

// Version 2 is version 1 with the payment and the form for a new colleague.
func TestVersion2(t *testing.T) {
	c := All[2]
	if c == nil || len(c.Tools) != len(All[1].Tools)+2 {
		t.Fatalf("version 2 = %+v", c)
	}
	for i, old := range All[1].Tools {
		tool := c.Tools[i]
		if tool.Name != old.Name || tool.Description != old.Description || tool.Writes != old.Writes || !bytes.Equal(tool.Parameters, old.Parameters) {
			t.Errorf("%s changed", old.Name)
		}
	}
	for code := range All[1].ErrorCodes {
		if c.ErrorCodes[code] != All[1].ErrorCodes[code] {
			t.Errorf("error code %s changed", code)
		}
	}
	for _, code := range []string{"ai.payments.record", "finance.record", "ai.employees.add", "employees.add", "mobile.use", "amount_not_whole"} {
		if c.ErrorCodes[code] == "" {
			t.Errorf("no text for %s", code)
		}
	}
	for name, writes := range map[string]bool{"record_payment": true, "open_member_form": false} {
		if tool := c.Find(name); tool == nil || tool.Writes != writes || tool.Unavailable == "" {
			t.Errorf("%s = %+v", name, tool)
		}
	}
	// No tool makes a user, sets a role or gives access (AC-223).
	if slices.ContainsFunc(c.Tools, func(t Tool) bool { return strings.Contains(t.Name, "role") || strings.Contains(t.Name, "user") }) {
		t.Error("a tool for users or roles")
	}
}

func TestVersion2Checks(t *testing.T) {
	for _, test := range []struct {
		tool, text string
		ok         bool
	}{
		{"record_payment", `{"patient":"p_x7q2mk9a4b","amount":2000000,"unit":"toman","method":"cash"}`, true},
		{"record_payment", `{"patient":"p_x7q2mk9a4b","amount":500,"unit":"unstated"}`, true},
		{"record_payment", `{"patient":"p_x7q2mk9a4b","unit":"unstated","formOnly":"discount"}`, true},
		// The last row of the amount table (AC-206).
		{"record_payment", `{"patient":"p_x7q2mk9a4b","amount":0,"unit":"toman"}`, false},
		{"record_payment", `{"patient":"p_x7q2mk9a4b","amount":-5,"unit":"toman"}`, false},
		{"record_payment", `{"patient":"p_x7q2mk9a4b","amount":2.5,"unit":"toman"}`, false},
		{"record_payment", `{"patient":"p_x7q2mk9a4b","amount":1000000000000001,"unit":"toman"}`, false},
		{"record_payment", `{"patient":"p_x7q2mk9a4b","amount":2000000,"unit":"dollar"}`, false},
		{"record_payment", `{"patient":"p_x7q2mk9a4b","amount":2000000}`, false},
		{"record_payment", `{"patient":"p_x7q2mk9a4b","amount":2000000,"unit":"toman","method":"gold"}`, false},
		{"record_payment", `{"patient":"Ali","amount":2000000,"unit":"toman"}`, false},
		{"open_member_form", `{"fullName":"علی رضایی","doctor":true,"medicalCode":"۱۲۳۴۵","mobile":"0912 000 00 00"}`, true},
		{"open_member_form", `{"doctor":true}`, true},
		{"open_member_form", `{"fullName":"علی رضایی","doctor":true,"nationalCode":"1"}`, false},
		{"open_member_form", `{"fullName":"علی رضایی","doctor":true,"role":"manager"}`, false},
	} {
		if _, ok := All[2].Find(test.tool).Arguments(test.text); ok != test.ok {
			t.Errorf("%s(%s) accepted = %v", test.tool, test.text, ok)
		}
	}
	// What the model may learn (FR-112): nothing but how it ended.
	for _, test := range []struct {
		tool, text string
		ok         bool
	}{
		{"record_payment", `{"status":"recorded"}`, true},
		{"record_payment", `{"status":"shown"}`, true},
		{"record_payment", `{"status":"recorded","debt":1}`, false},
		{"open_member_form", `{"status":"shown"}`, true},
		{"open_member_form", `{"status":"added"}`, false},
	} {
		if _, ok := All[2].Find(test.tool).Result(test.text, today); ok != test.ok {
			t.Errorf("%s = %s accepted = %v", test.tool, test.text, ok)
		}
	}
}

// Version 3 is version 2 with other spellings of a searched name.
func TestVersion3(t *testing.T) {
	c := All[3]
	if c == nil || len(c.Tools) != len(All[2].Tools) || c.SystemPrompt != All[2].SystemPrompt {
		t.Fatalf("version 3 = %+v", c)
	}
	for i, old := range All[2].Tools {
		tool := c.Tools[i]
		searches := old.Name == "search_patients" || old.Name == "list_doctors"
		if tool.Name != old.Name || tool.Description != old.Description || tool.Writes != old.Writes || bytes.Equal(tool.Parameters, old.Parameters) == searches {
			t.Errorf("%s is not as expected", old.Name)
		}
	}
	for _, test := range []struct {
		text string
		ok   bool
	}{
		{`{"name":"بهادینی","spellings":["بهاءالدینی","بهاالدینی"]}`, true},
		{`{"name":"بهادینی","spellings":[]}`, true},
		{`{"name":"بهادینی"}`, true},
		{`{"name":"بهادینی","spellings":["۰۹۱۲۱۲۳۴۵۶۷"]}`, false},
		{`{"name":"بهادینی","spellings":["aa","bb","cc","dd","ee","ff","gg"]}`, false},
	} {
		for _, name := range []string{"search_patients", "list_doctors"} {
			if _, ok := c.Find(name).Arguments(test.text); ok != test.ok {
				t.Errorf("%s(%s) accepted = %v", name, test.text, ok)
			}
		}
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
