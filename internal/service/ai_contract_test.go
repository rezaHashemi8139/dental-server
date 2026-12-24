package service

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/gen/dental/v1/dentalv1connect"
	"dental-server/internal/secure"
)

func methodsOf(t *testing.T, file protoreflect.FileDescriptor, service protoreflect.Name) protoreflect.MethodDescriptors {
	t.Helper()
	descriptor := file.Services().ByName(service)
	if descriptor == nil {
		t.Fatalf("no service %s", service)
	}
	return descriptor.Methods()
}

// Every admin RPC refuses a call without the session cookie, without the CSRF token, with a
// desktop session or with a made-up cookie, before it touches the database (AC-103).
func TestAdminCallsNeedSessionAndCSRF(t *testing.T) {
	tokens, err := secure.NewTokenSigner(secure.RandomBytes(32))
	if err != nil {
		t.Fatal(err)
	}
	deps := &Deps{AdminTokens: tokens, Now: time.Now}
	path, handler := dentalv1connect.NewAdminServiceHandler(NewAdminService(deps), connect.WithInterceptors(AdminSessionInterceptor(deps)))
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	server := httptest.NewServer(mux)
	defer server.Close()

	cookie := adminTokenCookie + "=made-up"
	methods := methodsOf(t, dentalv1.File_dental_v1_admin_proto, "AdminService")
	ai := 0
	for i := range methods.Len() {
		name := string(methods.Get(i).Name())
		if name == "Login" {
			continue
		}
		if strings.Contains(name, "Ai") {
			ai++
		}
		for caller, headers := range map[string]map[string]string{
			"nobody":          {},
			"no CSRF token":   {"Cookie": cookie},
			"no cookie":       {csrfTokenHeader: "x"},
			"desktop session": {"Authorization": "Bearer x"},
			"false session":   {"Cookie": cookie, csrfTokenHeader: "x"},
		} {
			req, _ := http.NewRequestWithContext(t.Context(), "POST", server.URL+path+name, strings.NewReader("{}"))
			req.Header.Set("Content-Type", "application/json")
			for key, value := range headers {
				req.Header.Set(key, value)
			}
			res, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s, %s: HTTP %d, want 401", name, caller, res.StatusCode)
			}
		}
	}
	if ai < 40 {
		t.Errorf("only %d AI procedures were tried", ai)
	}
}

// Every change of an AI setting needs a reason (AC-101); a check, a refresh and an export do not.
func TestAiChangesNeedReason(t *testing.T) {
	methods := methodsOf(t, dentalv1.File_dental_v1_admin_proto, "AdminService")
	changes := 0
	for i := range methods.Len() {
		method := methods.Get(i)
		name := string(method.Name())
		reads := slices.ContainsFunc([]string{"Get", "List", "Preview", "Export", "Check", "Refresh", "RunAiSpendCheck"},
			func(prefix string) bool { return strings.HasPrefix(name, prefix) })
		if !strings.Contains(name, "Ai") || reads {
			continue
		}
		changes++
		messageType, err := protoregistry.GlobalTypes.FindMessageByName(method.Input().FullName())
		if err != nil {
			t.Fatal(err)
		}
		var invalid *protovalidate.ValidationError
		if err := protovalidate.Validate(messageType.New().Interface()); !errors.As(err, &invalid) ||
			!slices.ContainsFunc(invalid.Violations, func(v *protovalidate.Violation) bool {
				return protovalidate.FieldPathString(v.Proto.GetField()) == "reason"
			}) {
			t.Errorf("%s accepts a request without a reason: %v", name, err)
		}
	}
	if changes < 15 {
		t.Errorf("only %d changes were tried", changes)
	}
}

// A reason of blanks is none. Refused before the database is used, which is nil here.
func TestBlankReasonIsRefused(t *testing.T) {
	s := NewAdminService(&Deps{Now: time.Now})
	if _, err := s.SetAiEnabled(t.Context(), &dentalv1.SetAiEnabledRequest{Reason: " \t\n"}); !isReason(err, reasonInvalidArgument) {
		t.Errorf("error = %v", err)
	}
}

// What clinics see holds no cost, price, model or provider, and shares no message with the
// admin RPCs (AC-129, part 1).
func TestOwnersSeeNoCosts(t *testing.T) {
	banned := []string{"cost", "price", "rate", "markup", "multiplier", "margin", "pricing", "usd", "token", "model", "provider", "exact", "estimated", "pending"}
	shared := []protoreflect.FullName{"dental.v1.AiMonth", "dental.v1.AiBalances", "dental.v1.AiClinicBalance", "google.protobuf.Timestamp"}

	var walk func(m protoreflect.MessageDescriptor, found map[protoreflect.FullName]protoreflect.MessageDescriptor)
	walk = func(m protoreflect.MessageDescriptor, found map[protoreflect.FullName]protoreflect.MessageDescriptor) {
		if found[m.FullName()] != nil {
			return
		}
		found[m.FullName()] = m
		for i := range m.Fields().Len() {
			if inner := m.Fields().Get(i).Message(); inner != nil {
				walk(inner, found)
			}
		}
	}
	admin, assistant, owner := map[protoreflect.FullName]protoreflect.MessageDescriptor{},
		map[protoreflect.FullName]protoreflect.MessageDescriptor{}, map[protoreflect.FullName]protoreflect.MessageDescriptor{}
	methods := methodsOf(t, dentalv1.File_dental_v1_admin_proto, "AdminService")
	for i := range methods.Len() {
		// The clinic copy is what the owner sees, shown to an administrator.
		if methods.Get(i).Name() == "GetAiStatementClinicCopy" {
			walk(methods.Get(i).Output(), owner)
		} else {
			walk(methods.Get(i).Output(), admin)
		}
	}
	methods = methodsOf(t, dentalv1.File_dental_v1_assistant_proto, "AssistantService")
	for i := range methods.Len() {
		walk(methods.Get(i).Output(), assistant)
	}
	methods = methodsOf(t, dentalv1.File_dental_v1_billing_proto, "BillingService")
	reads := 0
	for i := range methods.Len() {
		if strings.Contains(string(methods.Get(i).Name()), "MyAi") {
			reads++
			walk(methods.Get(i).Output(), owner)
		}
	}
	if reads != 3 || len(assistant) < 5 {
		t.Fatalf("%d owner reads, %d assistant messages", reads, len(assistant))
	}

	for part, messages := range map[string]map[protoreflect.FullName]protoreflect.MessageDescriptor{"assistant": assistant, "owner": owner} {
		for name, m := range messages {
			if admin[name] != nil && !slices.Contains(shared, name) {
				t.Errorf("%s is also an admin message", name)
			}
			for i := range m.Fields().Len() {
				field := string(m.Fields().Get(i).Name())
				for _, word := range banned {
					if strings.Contains(field, word) {
						t.Errorf("%s.%s contains %q", name, field, word)
					}
				}
				if part == "owner" && slices.ContainsFunc([]string{"calls", "turns", "requests"}, func(word string) bool { return strings.Contains(field, word) }) {
					t.Errorf("%s.%s is a number of calls", name, field)
				}
			}
		}
	}
	month := (&dentalv1.AiMonth{}).ProtoReflect().Descriptor().Fields()
	if month.Len() != 2 || month.ByName("year") == nil || month.ByName("month") == nil {
		t.Error("AiMonth has other fields than year and month")
	}
}
