package service

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
)

// The list of treatment types (TreatmentType in proto/dental/v1/patient.proto): kept
// by the administrators here, sent to every installation by SyncService.Pull.

const treatmentTypeColumns = `tt.id, tt.name, tt.active, tt.tooth_effect`

// toothEffectNames are the values of treatment_types.tooth_effect.
var toothEffectNames = map[dentalv1.ToothEffect]string{
	dentalv1.ToothEffect_TOOTH_EFFECT_UNSPECIFIED: "",
	dentalv1.ToothEffect_TOOTH_EFFECT_FILLING:     "filling",
	dentalv1.ToothEffect_TOOTH_EFFECT_ROOT_CANAL:  "root_canal",
	dentalv1.ToothEffect_TOOTH_EFFECT_CROWN:       "crown",
	dentalv1.ToothEffect_TOOTH_EFFECT_EXTRACTION:  "extraction",
	dentalv1.ToothEffect_TOOTH_EFFECT_IMPLANT:     "implant",
}

func toothEffectFromName(name string) dentalv1.ToothEffect {
	for e, n := range toothEffectNames {
		if n == name {
			return e
		}
	}
	return dentalv1.ToothEffect_TOOTH_EFFECT_UNSPECIFIED
}

// scanTreatmentType reads treatmentTypeColumns, then `extra`.
func scanTreatmentType(row pgx.Row, extra ...any) (*dentalv1.TreatmentType, error) {
	var id pgtype.UUID
	var effect string
	tt := &dentalv1.TreatmentType{}
	if err := row.Scan(append([]any{&id, &tt.Name, &tt.Active, &effect}, extra...)...); err != nil {
		return nil, err
	}
	tt.Id = uuidBytes(id)
	tt.ToothEffect = toothEffectFromName(effect)
	return tt, nil
}

// queryTreatmentTypes runs a query selecting treatmentTypeColumns plus one bigint (a revision).
func queryTreatmentTypes(ctx context.Context, q querier, sql string, args ...any) ([]*dentalv1.TreatmentType, []int64, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, nil, err
	}
	var types []*dentalv1.TreatmentType
	var revisions []int64
	for rows.Next() {
		var revision int64
		tt, err := scanTreatmentType(rows, &revision)
		if err != nil {
			rows.Close()
			return nil, nil, err
		}
		types = append(types, tt)
		revisions = append(revisions, revision)
	}
	return types, revisions, rows.Err()
}

func (s *AdminService) ListTreatmentTypes(ctx context.Context, _ *dentalv1.ListTreatmentTypesRequest) (*dentalv1.ListTreatmentTypesResponse, error) {
	rows, err := s.d.DB.Query(ctx, `
		SELECT `+treatmentTypeColumns+`,
		       (SELECT count(*) FROM treatments t WHERE t.treatment_type_id = tt.id AND t.deleted_at IS NULL),
		       tt.created_at, tt.updated_at
		FROM treatment_types tt
		ORDER BY tt.active DESC, tt.name_key, tt.id`)
	if err != nil {
		return nil, internal(err)
	}
	defer rows.Close()

	res := &dentalv1.ListTreatmentTypesResponse{}
	for rows.Next() {
		var treatments int64
		var createdAt, updatedAt time.Time
		item := &dentalv1.TreatmentTypeListItem{}
		if item.TreatmentType, err = scanTreatmentType(rows, &treatments, &createdAt, &updatedAt); err != nil {
			return nil, internal(err)
		}
		item.TreatmentCount = uint32(treatments)
		item.CreatedAt, item.UpdatedAt = timestamppb.New(createdAt), timestamppb.New(updatedAt)
		res.TreatmentTypes = append(res.TreatmentTypes, item)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err)
	}
	return res, nil
}

func (s *AdminService) CreateTreatmentType(ctx context.Context, req *dentalv1.CreateTreatmentTypeRequest) (*dentalv1.CreateTreatmentTypeResponse, error) {
	key := supplierNameKey(req.GetName())
	if key == "" {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidTreatmentTypeName)
	}
	adminID := adminSessionFrom(ctx).AdminID
	tt, err := s.saveTreatmentType(ctx, `
		INSERT INTO treatment_types AS tt (name, name_key, tooth_effect, created_by, updated_by)
		VALUES ($1, $2, $3, $4, $4)
		RETURNING `+treatmentTypeColumns,
		req.GetName(), key, toothEffectNames[req.GetToothEffect()], adminID)
	if err != nil {
		return nil, err
	}
	return &dentalv1.CreateTreatmentTypeResponse{TreatmentType: tt}, nil
}

func (s *AdminService) UpdateTreatmentType(ctx context.Context, req *dentalv1.UpdateTreatmentTypeRequest) (*dentalv1.UpdateTreatmentTypeResponse, error) {
	id, ok := toUUID(req.GetId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	key := supplierNameKey(req.GetName())
	if key == "" {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidTreatmentTypeName)
	}
	tt, err := s.saveTreatmentType(ctx, `
		UPDATE treatment_types tt SET name = $2, name_key = $3, active = $4, tooth_effect = $5, updated_by = $6,
		                              updated_at = now(), revision = nextval('sync_revision_seq')
		WHERE tt.id = $1
		RETURNING `+treatmentTypeColumns,
		id, req.GetName(), key, req.GetActive(), toothEffectNames[req.GetToothEffect()], adminSessionFrom(ctx).AdminID)
	if err != nil {
		return nil, err
	}
	return &dentalv1.UpdateTreatmentTypeResponse{TreatmentType: tt}, nil
}

// saveTreatmentType runs sql, an INSERT or UPDATE of one treatment type returning
// treatmentTypeColumns, under syncWriteLock: its revision comes from the sync
// sequence, so it must become visible in the order it was taken, or an installation
// could pull past it and never get the change (see syncWriteLock).
func (s *AdminService) saveTreatmentType(ctx context.Context, sql string, args ...any) (*dentalv1.TreatmentType, error) {
	tx, err := s.d.DB.Begin(ctx)
	if err != nil {
		return nil, internal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(syncWriteLock)); err != nil {
		return nil, internal(err)
	}
	tt, err := scanTreatmentType(tx.QueryRow(ctx, sql, args...))
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, fail(connect.CodeNotFound, reasonTreatmentTypeNotFound)
	case uniqueViolation(err, "treatment_types_name_key_key"):
		return nil, fail(connect.CodeAlreadyExists, reasonTreatmentTypeNameTaken)
	case err != nil:
		return nil, internal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, internal(err)
	}
	return tt, nil
}
