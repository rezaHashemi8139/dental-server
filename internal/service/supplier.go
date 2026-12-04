package service

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/gen/dental/v1/dentalv1connect"
)

// SupplierService lets clinics find shared suppliers (see proto/dental/v1/supplier.proto).
// Suppliers themselves are written by SyncService (pushSupplier).
type SupplierService struct {
	d *Deps
}

var _ dentalv1connect.SupplierServiceHandler = (*SupplierService)(nil)

func NewSupplierService(d *Deps) *SupplierService {
	return &SupplierService{d: d}
}

// Reasons for RejectedRecord.reason, for suppliers.
const (
	rejectUnknownCity           = "unknown_city"
	rejectInvalidSupplierName   = "invalid_supplier_name"
	rejectSupplierMobileTaken   = "supplier_mobile_taken"
	rejectSupplierLandlineTaken = "supplier_landline_taken"
	rejectSupplierNameTaken     = "supplier_name_taken"
)

// SearchSuppliersRequest.query needs at least this many characters after trimming.
const minSupplierSearchQuery = 3

var supplierKindNames = map[dentalv1.SupplierKind]string{
	dentalv1.SupplierKind_SUPPLIER_KIND_INDIVIDUAL: "individual",
	dentalv1.SupplierKind_SUPPLIER_KIND_COMPANY:    "company",
	dentalv1.SupplierKind_SUPPLIER_KIND_WORKSHOP:   "workshop",
}

func supplierKindFromName(name string) dentalv1.SupplierKind {
	for k, n := range supplierKindNames {
		if n == name {
			return k
		}
	}
	return dentalv1.SupplierKind_SUPPLIER_KIND_UNSPECIFIED
}

// supplierNameKey is a supplier's name as compared for uniqueness and search (see
// Supplier.name): Arabic yeh and kaf become Persian yeh and keheh, zero-width
// non-joiners and tatweels are dropped, Persian and Arabic-Indic digits become ASCII
// digits, letters are lower case, and every run of white space is one space, with
// none at either end. The desktop app must derive the same key when it compares
// names offline.
func supplierNameKey(name string) string {
	var b strings.Builder
	space := false
	for _, r := range name {
		switch {
		case r == 'ي': // ARABIC LETTER YEH
			r = 'ی' // ARABIC LETTER FARSI YEH
		case r == 'ك': // ARABIC LETTER KAF
			r = 'ک' // ARABIC LETTER KEHEH
		case r == '‌' || r == 'ـ': // ZERO WIDTH NON-JOINER, ARABIC TATWEEL
			continue
		case r >= '۰' && r <= '۹': // EXTENDED ARABIC-INDIC (Persian) DIGITS
			r = '0' + (r - '۰')
		case r >= '٠' && r <= '٩': // ARABIC-INDIC DIGITS
			r = '0' + (r - '٠')
		case unicode.IsSpace(r):
			space = b.Len() > 0
			continue
		}
		if space {
			b.WriteByte(' ')
			space = false
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

// supplierPhoneQuery is a search query as a mobile or landline number to look for:
// its digits with "+98", "0098" or "98" before a mobile number taken as "0", or ""
// when the query is not a number. key is the query's supplierNameKey, so Persian
// and Arabic digits are already ASCII.
func supplierPhoneQuery(key string) string {
	digits := strings.NewReplacer(" ", "", "-", "", "(", "", ")", "").Replace(key)
	for _, prefix := range []string{"+98", "0098", "98"} {
		if rest, ok := strings.CutPrefix(digits, prefix); ok && strings.HasPrefix(rest, "9") && len(rest) == 10 {
			digits = "0" + rest
			break
		}
	}
	if digits == "" || strings.Trim(digits, "0123456789") != "" {
		return ""
	}
	return digits
}

// pushSupplier stores a supplier if it is new, or if it is a newer change from a
// clinic linked to it, and links it to the session's clinic. A clinic that is not
// linked (yet, or any more) only gets linked: its copy does not change the
// supplier's details. A supplier with deleted_at unlinks the clinic instead.
// Returns a reject reason and, for the supplier_*_taken reasons, the existing
// supplier's id; or "".
//
// Runs under syncWriteLock, so no other push can store a duplicate between the
// check and the write.
func pushSupplier(ctx context.Context, tx pgx.Tx, session Session, s *dentalv1.Supplier, now time.Time) (string, []byte, error) {
	id := optionalUUID(s.GetId())
	updatedAt := clientTime(s.GetUpdatedAt(), now)

	if s.GetDeletedAt() != nil {
		// The clinic stops using it. Its link stays as a tombstone, for the clinic's
		// other installations (Pull).
		_, err := tx.Exec(ctx, `
			UPDATE clinic_suppliers SET deleted_at = $3, revision = nextval('sync_revision_seq')
			WHERE clinic_id = $1 AND supplier_id = $2 AND deleted_at IS NULL`,
			session.ClinicID, id, clientTime(s.GetDeletedAt(), now))
		return "", nil, err
	}

	var storedAt time.Time
	var linked bool
	err := tx.QueryRow(ctx, `
		SELECT s.updated_at, EXISTS (SELECT 1 FROM clinic_suppliers
		                             WHERE clinic_id = $2 AND supplier_id = s.id AND deleted_at IS NULL)
		FROM suppliers s WHERE s.id = $1`,
		id, session.ClinicID,
	).Scan(&storedAt, &linked)
	exists := err == nil
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return "", nil, err
	case !linked:
		// Found with SearchSuppliers, or used again after a delete: the clinic
		// starts using it as it is.
		return "", nil, linkSupplier(ctx, tx, session.ClinicID, id)
	case !storedAt.Before(updatedAt):
		// The server's copy is newer: the next Pull returns it.
		return "", nil, nil
	}

	nameKey := supplierNameKey(s.GetName())
	if nameKey == "" {
		return rejectInvalidSupplierName, nil, nil
	}
	var provinceID pgtype.Int2
	var cityID pgtype.Int4
	if s.GetCityId() != 0 {
		cityID = pgtype.Int4{Int32: int32(s.GetCityId()), Valid: true}
		err := tx.QueryRow(ctx, `SELECT province_id FROM cities WHERE id = $1`, cityID).Scan(&provinceID)
		if errors.Is(err, pgx.ErrNoRows) {
			return rejectUnknownCity, nil, nil
		}
		if err != nil {
			return "", nil, err
		}
	}

	// The same supplier as another one (see SupplierService): by mobile, then by
	// landline, then by name and city when one of the two has no phone at all.
	var existing pgtype.UUID
	var match int
	err = tx.QueryRow(ctx, `
		SELECT id, CASE WHEN $2 <> '' AND mobile = $2 THEN 1
		                WHEN $3 <> '' AND landline = $3 THEN 2
		                ELSE 3 END AS match
		FROM suppliers
		WHERE id <> $1 AND (
			($2 <> '' AND mobile = $2) OR ($3 <> '' AND landline = $3)
			OR (name_key = $4 AND coalesce(city_id, 0) = $5
			    AND (($2 = '' AND $3 = '') OR (mobile = '' AND landline = ''))))
		ORDER BY match, created_at, id
		LIMIT 1`,
		id, s.GetMobile(), s.GetLandline(), nameKey, int64(s.GetCityId()),
	).Scan(&existing, &match)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return "", nil, err
	default:
		reason := [...]string{1: rejectSupplierMobileTaken, 2: rejectSupplierLandlineTaken, 3: rejectSupplierNameTaken}[match]
		return reason, uuidBytes(existing), nil
	}

	if exists {
		_, err = tx.Exec(ctx, `
			UPDATE suppliers SET kind = $2, name = $3, name_key = $4, mobile = $5, landline = $6, address = $7,
				province_id = $8, city_id = $9, updated_at = $10, updated_by = $11, updated_in = $12,
				revision = nextval('sync_revision_seq')
			WHERE id = $1`,
			id, supplierKindNames[s.GetKind()], s.GetName(), nameKey, s.GetMobile(), s.GetLandline(), s.GetAddress(),
			provinceID, cityID, updatedAt, session.UserID, session.ClinicID)
		return "", nil, err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO suppliers (id, kind, name, name_key, mobile, landline, address, province_id, city_id,
		                       created_by, created_in, updated_at, updated_by, updated_in)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $10, $11)`,
		id, supplierKindNames[s.GetKind()], s.GetName(), nameKey, s.GetMobile(), s.GetLandline(), s.GetAddress(),
		provinceID, cityID, session.UserID, session.ClinicID, updatedAt)
	if err != nil {
		return "", nil, err
	}
	return "", nil, linkSupplier(ctx, tx, session.ClinicID, id)
}

// linkSupplier makes sure the clinic receives the supplier's record, and may change
// it, from now on; also when the clinic had stopped using it.
func linkSupplier(ctx context.Context, tx pgx.Tx, clinicID, supplierID pgtype.UUID) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO clinic_suppliers (clinic_id, supplier_id) VALUES ($1, $2)
		ON CONFLICT (clinic_id, supplier_id) DO UPDATE SET deleted_at = NULL, revision = nextval('sync_revision_seq')
		WHERE clinic_suppliers.deleted_at IS NOT NULL`, clinicID, supplierID)
	return err
}

func (s *SupplierService) SearchSuppliers(ctx context.Context, req *dentalv1.SearchSuppliersRequest) (*dentalv1.SearchSuppliersResponse, error) {
	session := sessionFrom(ctx)
	if utf8.RuneCountInString(strings.TrimSpace(req.GetQuery())) < minSupplierSearchQuery {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	query := supplierNameKey(req.GetQuery())
	phone := supplierPhoneQuery(query)
	limit, offset := pageBounds(req.GetPage(), req.GetPageSize())

	// One row more than a page tells whether another page follows.
	rows, err := s.d.DB.Query(ctx, `
		WITH here AS (SELECT city_id, province_id FROM clinics WHERE id = $1)
		SELECT `+supplierColumns+`,
		       coalesce(s.city_id = here.city_id, false), coalesce(s.province_id = here.province_id, false)
		FROM suppliers s LEFT JOIN here ON true
		WHERE NOT EXISTS (SELECT 1 FROM clinic_suppliers cs
		                  WHERE cs.clinic_id = $1 AND cs.supplier_id = s.id AND cs.deleted_at IS NULL)
		  AND (strpos(s.name_key, $2) > 0
		       OR ($3 <> '' AND (strpos(s.mobile, $3) > 0 OR strpos(s.landline, $3) > 0)))
		ORDER BY ($3 <> '' AND (s.mobile = $3 OR s.landline = $3)) DESC, s.name_key = $2 DESC,
		         coalesce(s.city_id = here.city_id, false) DESC, coalesce(s.province_id = here.province_id, false) DESC,
		         s.name_key, s.id
		LIMIT $4 OFFSET $5`,
		session.ClinicID, query, phone, limit+1, offset)
	if err != nil {
		return nil, internal(err)
	}
	defer rows.Close()
	res := &dentalv1.SearchSuppliersResponse{}
	for rows.Next() {
		r := &dentalv1.SupplierSearchResult{}
		if r.Supplier, err = scanSupplier(rows, &r.SameCity, &r.SameProvince); err != nil {
			return nil, internal(err)
		}
		res.Results = append(res.Results, r)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err)
	}
	if int64(len(res.Results)) > limit {
		res.Results, res.HasMore = res.Results[:limit], true
	}
	return res, nil
}

const supplierColumns = `s.id, s.kind, s.name, s.mobile, s.landline, s.address, s.city_id, s.updated_at`

// querySuppliers runs a query selecting supplierColumns plus a timestamptz (when
// the clinic stopped using it, or NULL) and a bigint (a revision).
func querySuppliers(ctx context.Context, q querier, sql string, args ...any) ([]*dentalv1.Supplier, []int64, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, nil, err
	}
	var suppliers []*dentalv1.Supplier
	var revisions []int64
	for rows.Next() {
		var revision int64
		var deletedAt pgtype.Timestamptz
		s, err := scanSupplier(rows, &deletedAt, &revision)
		if err != nil {
			rows.Close()
			return nil, nil, err
		}
		if deletedAt.Valid {
			s.DeletedAt = timestamppb.New(deletedAt.Time)
		}
		suppliers = append(suppliers, s)
		revisions = append(revisions, revision)
	}
	return suppliers, revisions, rows.Err()
}

// scanSupplier reads supplierColumns, then `extra`.
func scanSupplier(row pgx.Row, extra ...any) (*dentalv1.Supplier, error) {
	var id pgtype.UUID
	var kind string
	var cityID pgtype.Int4
	var updatedAt time.Time
	s := &dentalv1.Supplier{}
	dest := append([]any{&id, &kind, &s.Name, &s.Mobile, &s.Landline, &s.Address, &cityID, &updatedAt}, extra...)
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	s.Id = uuidBytes(id)
	s.Kind = supplierKindFromName(kind)
	if cityID.Valid {
		s.CityId = uint32(cityID.Int32)
	}
	s.UpdatedAt = timestamppb.New(updatedAt)
	return s, nil
}
