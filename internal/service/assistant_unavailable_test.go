package service

import (
	"strings"
	"testing"

	"dental-server/internal/ai/catalog"
	"dental-server/internal/ai/provider"
	"dental-server/internal/languages"
)

// What cannot be done on a phone, or with the currency in use, is not told as a matter of the role
// (AC-235); it stays so after the tools' results came back.
func TestUnavailableIsNotTheRole(t *testing.T) {
	const denied = "The user's role does not allow these actions through this assistant: "
	e := newAssistantEnv(t, searchThenAnswer)
	req := startRequest(1, "Add a doctor")
	req.ToolCatalogVersion = 2
	for _, tool := range catalog.All[2].Tools {
		if tool.Name != "open_member_form" && tool.Name != "cancel_appointment" {
			req.AllowedTools = append(req.AllowedTools, tool.Name)
		}
	}
	req.AllowedTools = req.AllowedTools[5:] // startRequest's own
	req.UnavailableTools = []string{"open_member_form"}
	e.submit(results(e.start(req), oneMatch))
	for i, sent := range e.ai.Requests() {
		system := sent.Messages[0].Content
		if !strings.Contains(system, "whatever the user's role is:\n- open_member_form: a colleague is added on the computer") {
			t.Errorf("request %d does not say what is not possible here: %s", i, system)
		}
		if !strings.Contains(system, denied+"cancel_appointment.\n") {
			t.Errorf("request %d blames the role for something else: %s", i, system)
		}
		if len(sent.Tools) != len(req.AllowedTools) {
			t.Errorf("request %d offers %d tools", i, len(sent.Tools))
		}
	}
}

// The assistant names the pages as the app does, in the user's language, and no placeholder is left.
func TestPagesAreNamedAsInTheApp(t *testing.T) {
	all, err := languages.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range all {
		nav, err := languages.Texts(l.Code, "nav")
		if err != nil {
			t.Fatal(err)
		}
		patients, err := languages.Texts(l.Code, "patients")
		if err != nil {
			t.Fatal(err)
		}
		o := offered(catalog.All[2], nil)
		if err := o.setUnavailable([]string{"record_payment", "open_member_form"}); err != nil {
			t.Fatal(err)
		}
		prompt := o.systemPrompt(&turnClient{Language: l.Code, ISOWeekday: 1})
		for _, name := range []string{nav["employees"], nav["roles"], patients["records.finance.title"]} {
			if name == "" || !strings.Contains(prompt, "\""+name+"\"") {
				t.Errorf("%s: page %q is not named", l.Code, name)
			}
		}
		if strings.ContainsAny(prompt, "{}") {
			t.Errorf("%s: a placeholder is left", l.Code)
		}
	}
}

// Without anything unavailable a desktop of version 1 gets the prompt it always had.
func TestVersion1PromptIsUnchanged(t *testing.T) {
	prompt := offered(catalog.All[1], nil).systemPrompt(&turnClient{Language: "fa", ISOWeekday: 1})
	if !strings.HasPrefix(prompt, catalog.All[1].SystemPrompt+"\n\nNow: ") || strings.Contains(prompt, "not possible here, whatever") {
		t.Error(prompt)
	}
}

// A payment and a booking in one step are two changes, so the answer is refused as a whole.
func TestPaymentIsAChange(t *testing.T) {
	pay := provider.ToolCall{Name: "record_payment", Arguments: `{"patient":"p_x7q2mk9a4b","amount":2000000,"unit":"toman"}`}
	book := provider.ToolCall{Name: "create_appointment", Arguments: `{"patient":"p_x7q2mk9a4b","date":{"relativeDays":1},"time":"16:30"}`}
	for _, test := range []struct {
		calls []provider.ToolCall
		ok    bool
	}{{[]provider.ToolCall{pay}, true}, {[]provider.ToolCall{pay, book}, false}, {[]provider.ToolCall{pay, pay}, false}} {
		e := newAssistantEnv(t, func(int, provider.ChatRequest) (provider.ChatReply, error) { return calls(test.calls...), nil })
		req := startRequest(1, "2 million cash from Ahmadi")
		req.ToolCatalogVersion, req.AllowedTools = 2, append(req.AllowedTools, "record_payment")
		if turn := e.start(req); (turn.GetStatus() == toolsRequired) != test.ok {
			t.Errorf("%d calls: %v", len(test.calls), turn)
		}
	}
}
