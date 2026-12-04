package service

import (
	"bytes"
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/gen/dental/v1/dentalv1connect"
)

// The desktop app derives the same keys when it compares supplier names offline.
func TestSupplierNameKey(t *testing.T) {
	for name, want := range map[string]string{
		"لابراتوار نوین":      "لابراتوار نوین",
		"لابراتوار  \t نوين":  "لابراتوار نوین",      // Arabic yeh, spaces
		"لابراتــوار نوین":    "لابراتوار نوین",      // tatweel
		"دندان‌سازی پارسا":    "دندانسازی پارسا",     // zero-width non-joiner
		"كيميا Dental":        "کیمیا dental",        // Arabic kaf and yeh, case
		"لابراتوار ۱۲۳ و ٤٥٦": "لابراتوار 123 و 456", // Persian and Arabic-Indic digits
		"  Lab  ":             "lab",
		"ـ":                   "",
	} {
		if got := supplierNameKey(name); got != want {
			t.Errorf("supplierNameKey(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestSupplierPhoneQuery(t *testing.T) {
	for query, want := range map[string]string{
		"09121234567":    "09121234567",
		"+989121234567":  "09121234567",
		"00989121234567": "09121234567",
		"989121234567":   "09121234567",
		"0912 123-4567":  "09121234567",
		"021":            "021",
		"lab":            "",
		"":               "",
	} {
		if got := supplierPhoneQuery(query); got != want {
			t.Errorf("supplierPhoneQuery(%q) = %q, want %q", query, got, want)
		}
	}
}

func (e *testEnv) suppliers(token string) dentalv1connect.SupplierServiceClient {
	return dentalv1connect.NewSupplierServiceClient(e.server.Client(), e.server.URL, connect.WithGRPC(),
		connect.WithInterceptors(bearer(token)))
}

func testSupplier(id byte, name, mobile, landline string, cityID uint32, updatedAt time.Time) *dentalv1.Supplier {
	return &dentalv1.Supplier{
		Id:        []byte{id, 9, 8, 7, 6, 5, 4, 3, 2, 1, 0, 1, 2, 3, 4, 5},
		Kind:      dentalv1.SupplierKind_SUPPLIER_KIND_WORKSHOP,
		Name:      name,
		Mobile:    mobile,
		Landline:  landline,
		CityId:    cityID,
		UpdatedAt: timestamppb.New(updatedAt),
	}
}

// pushSuppliers pushes suppliers and returns the rejected ones by Supplier.id.
func pushSuppliers(t *testing.T, client dentalv1connect.SyncServiceClient, suppliers ...*dentalv1.Supplier) map[string]*dentalv1.RejectedRecord {
	t.Helper()
	res, err := client.Push(context.Background(), &dentalv1.PushRequest{Suppliers: suppliers})
	if err != nil {
		t.Fatal(err)
	}
	rejected := map[string]*dentalv1.RejectedRecord{}
	for _, r := range res.GetRejected() {
		rejected[string(r.GetId())] = r
	}
	if int(res.GetAccepted())+len(rejected) != len(suppliers) {
		t.Fatalf("push: %v", res)
	}
	return rejected
}

func TestSupplierSharing(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	aliceToken, bobToken := e.clinicToken(1, "alice"), e.clinicToken(2, "bob")
	alice, bob := e.sync(aliceToken), e.sync(bobToken)
	bobSearch := e.suppliers(bobToken)
	now := time.Now()

	lab := testSupplier(1, "لابراتوار نوین", "09121112233", "", 1, now.Add(-time.Hour))
	if rejected := pushSuppliers(t, alice, lab); len(rejected) != 0 {
		t.Fatalf("rejected: %v", rejected)
	}

	// Alice is linked to it: her search leaves it out; Bob's finds it, by name or phone.
	res, err := e.suppliers(aliceToken).SearchSuppliers(ctx, &dentalv1.SearchSuppliersRequest{Query: "نوین"})
	if err != nil || len(res.GetResults()) != 0 {
		t.Fatalf("alice search: %v %v", res, err)
	}
	for _, query := range []string{"نوين", "لابراتوار", "+98 912 111 2233", "1112233"} {
		res, err := bobSearch.SearchSuppliers(ctx, &dentalv1.SearchSuppliersRequest{Query: query})
		if err != nil || len(res.GetResults()) != 1 || !bytes.Equal(res.GetResults()[0].GetSupplier().GetId(), lab.GetId()) {
			t.Fatalf("bob search %q: %v %v", query, res, err)
		}
		if r := res.GetResults()[0]; !r.GetSameCity() || !r.GetSameProvince() || res.GetHasMore() {
			t.Fatalf("bob search %q: %v", query, res)
		}
	}
	_, err = bobSearch.SearchSuppliers(ctx, &dentalv1.SearchSuppliersRequest{Query: "  ab "})
	wantCode(t, err, connect.CodeInvalidArgument, reasonInvalidArgument)

	// Bob starts using it: his newer copy links him but changes nothing.
	changed := testSupplier(1, "Bob's name", "09121112233", "", 1, now)
	if rejected := pushSuppliers(t, bob, changed); len(rejected) != 0 {
		t.Fatalf("rejected: %v", rejected)
	}
	b := pullAll(t, bob, 0)
	if len(b.GetSuppliers()) != 1 || b.GetSuppliers()[0].GetName() != lab.GetName() {
		t.Fatalf("bob pulled %v", b.GetSuppliers())
	}

	// Now linked, his change wins; Alice receives it.
	a := pullAll(t, alice, 0)
	changed.UpdatedAt = timestamppb.New(now.Add(time.Minute))
	if rejected := pushSuppliers(t, bob, changed); len(rejected) != 0 {
		t.Fatalf("rejected: %v", rejected)
	}
	a = pullAll(t, alice, a.GetRevision())
	if len(a.GetSuppliers()) != 1 || a.GetSuppliers()[0].GetName() != "Bob's name" {
		t.Fatalf("alice pulled %v", a.GetSuppliers())
	}

	// An older change is accepted and left as it is.
	if rejected := pushSuppliers(t, alice, lab); len(rejected) != 0 {
		t.Fatalf("rejected: %v", rejected)
	}
	if a := pullAll(t, alice, a.GetRevision()); len(a.GetSuppliers()) != 0 {
		t.Fatalf("alice pulled %v", a.GetSuppliers())
	}
}

func TestSupplierUniqueness(t *testing.T) {
	e := newTestEnv(t)
	alice := e.sync(e.clinicToken(1, "alice"))
	bob := e.sync(e.clinicToken(2, "bob"))
	at := time.Now().Add(-time.Hour)

	withMobile := testSupplier(1, "Lab A", "09121112233", "", 1, at)
	withLandline := testSupplier(2, "Lab B", "", "02188001122", 1, at)
	withoutPhone := testSupplier(3, "Lab C", "", "", 1, at)
	nowhere := testSupplier(4, "Lab D", "", "", 0, at)
	if rejected := pushSuppliers(t, alice, withMobile, withLandline, withoutPhone, nowhere); len(rejected) != 0 {
		t.Fatalf("rejected: %v", rejected)
	}

	for _, c := range []struct {
		name     string
		supplier *dentalv1.Supplier
		reason   string
		existing *dentalv1.Supplier
	}{
		{"same mobile", testSupplier(10, "Other", "09121112233", "", 0, at), rejectSupplierMobileTaken, withMobile},
		{"same landline", testSupplier(11, "Other", "", "02188001122", 0, at), rejectSupplierLandlineTaken, withLandline},
		{"mobile before landline", testSupplier(12, "Other", "09121112233", "02188001122", 0, at), rejectSupplierMobileTaken, withMobile},
		{"no phone, same name", testSupplier(13, "lab  c", "", "", 1, at), rejectSupplierNameTaken, withoutPhone},
		{"no phone, same name, no city", testSupplier(14, "Lab D", "", "", 0, at), rejectSupplierNameTaken, nowhere},
		{"no phone, name of one with a phone", testSupplier(15, "Lab A", "", "", 1, at), rejectSupplierNameTaken, withMobile},
		{"phone, name of one without", testSupplier(16, "Lab C", "09129998877", "", 1, at), rejectSupplierNameTaken, withoutPhone},
		{"unknown city", testSupplier(17, "Lab E", "", "", 999999, at), rejectUnknownCity, nil},
		{"empty name key", testSupplier(18, "ـ", "", "", 0, at), rejectInvalidSupplierName, nil},
	} {
		r := pushSuppliers(t, bob, c.supplier)[string(c.supplier.GetId())]
		if r.GetReason() != c.reason || !bytes.Equal(r.GetExistingId(), c.existing.GetId()) {
			t.Errorf("%s: rejected %v", c.name, r)
		}
	}

	// Different phones: the same name is another business (another branch).
	branch := testSupplier(20, "Lab A", "09125554433", "", 1, at)
	// Same name in another city.
	elsewhere := testSupplier(21, "Lab C", "", "", 2, at)
	if rejected := pushSuppliers(t, bob, branch, elsewhere); len(rejected) != 0 {
		t.Fatalf("rejected: %v", rejected)
	}

	// A change that would make a duplicate is rejected; the server keeps its copy.
	edit := testSupplier(20, "Lab A", "09121112233", "", 1, at.Add(time.Minute))
	r := pushSuppliers(t, bob, edit)[string(edit.GetId())]
	if r.GetReason() != rejectSupplierMobileTaken || !bytes.Equal(r.GetExistingId(), withMobile.GetId()) {
		t.Fatalf("edit rejected %v", r)
	}
	for _, s := range pullAll(t, bob, 0).GetSuppliers() {
		if bytes.Equal(s.GetId(), branch.GetId()) && s.GetMobile() != branch.GetMobile() {
			t.Fatalf("stored %v", s)
		}
	}
	// A supplier's own values are no duplicate of itself.
	edit.Mobile = branch.GetMobile()
	if rejected := pushSuppliers(t, bob, edit); len(rejected) != 0 {
		t.Fatalf("rejected: %v", rejected)
	}
}

func TestSupplierSearchOrder(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	alice := e.sync(e.clinicToken(1, "alice"))
	search := e.suppliers(e.clinicToken(2, "bob")) // Bob's clinic is in city 1 (registerRequest).
	at := time.Now().Add(-time.Hour)

	var otherProvince, sameProvince uint32
	if err := e.deps.DB.QueryRow(ctx, `SELECT id FROM cities WHERE province_id <> (SELECT province_id FROM cities WHERE id = 1) ORDER BY id LIMIT 1`).Scan(&otherProvince); err != nil {
		t.Fatal(err)
	}
	if err := e.deps.DB.QueryRow(ctx, `SELECT id FROM cities WHERE province_id = (SELECT province_id FROM cities WHERE id = 1) AND id <> 1 ORDER BY id LIMIT 1`).Scan(&sameProvince); err != nil {
		t.Fatal(err)
	}
	far := testSupplier(1, "Dental Lab Far", "", "", otherProvince, at)
	near := testSupplier(2, "Dental Lab Near", "", "", sameProvince, at)
	here := testSupplier(3, "Dental Lab Here", "", "", 1, at)
	exactName := testSupplier(4, "Dental Lab", "", "", otherProvince, at)
	byPhone := testSupplier(5, "Zed", "09121234000", "", otherProvince, at)
	if rejected := pushSuppliers(t, alice, far, near, here, exactName, byPhone); len(rejected) != 0 {
		t.Fatalf("rejected: %v", rejected)
	}

	res, err := search.SearchSuppliers(ctx, &dentalv1.SearchSuppliersRequest{Query: "dental lab"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range res.GetResults() {
		got = append(got, r.GetSupplier().GetName())
	}
	want := []string{"Dental Lab", "Dental Lab Here", "Dental Lab Near", "Dental Lab Far"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}

	// Pages.
	res, err = search.SearchSuppliers(ctx, &dentalv1.SearchSuppliersRequest{Query: "dental lab", Page: 2, PageSize: 3})
	if err != nil || len(res.GetResults()) != 1 || res.GetHasMore() || res.GetResults()[0].GetSupplier().GetName() != "Dental Lab Far" {
		t.Fatalf("page 2: %v %v", res, err)
	}
	res, err = search.SearchSuppliers(ctx, &dentalv1.SearchSuppliersRequest{Query: "dental lab", PageSize: 3})
	if err != nil || len(res.GetResults()) != 3 || !res.GetHasMore() {
		t.Fatalf("page 1: %v %v", res, err)
	}

	// An exact phone comes first.
	res, err = search.SearchSuppliers(ctx, &dentalv1.SearchSuppliersRequest{Query: "09121234000"})
	if err != nil || len(res.GetResults()) != 1 || res.GetResults()[0].GetSupplier().GetName() != "Zed" {
		t.Fatalf("by phone: %v %v", res, err)
	}
}
