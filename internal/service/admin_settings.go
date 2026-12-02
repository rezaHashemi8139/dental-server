package service

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
)

// Server-wide settings, and the offline access of single installations (see offlineAccess).

const serverSettingsFields = `extract(epoch FROM offline_access)::bigint, extract(epoch FROM session_ttl)::bigint, updated_at`

func scanServerSettings(row pgx.Row) (*dentalv1.ServerSettings, error) {
	var offlineSeconds, sessionSeconds int64
	var updatedAt time.Time
	if err := row.Scan(&offlineSeconds, &sessionSeconds, &updatedAt); err != nil {
		return nil, err
	}
	return &dentalv1.ServerSettings{
		OfflineAccess: durationpb.New(time.Duration(offlineSeconds) * time.Second),
		SessionTtl:    durationpb.New(time.Duration(sessionSeconds) * time.Second),
		UpdatedAt:     timestamppb.New(updatedAt),
	}, nil
}

func (s *AdminService) GetServerSettings(ctx context.Context, _ *dentalv1.GetServerSettingsRequest) (*dentalv1.GetServerSettingsResponse, error) {
	settings, err := scanServerSettings(s.d.DB.QueryRow(ctx, `SELECT `+serverSettingsFields+` FROM server_settings`))
	if err != nil {
		return nil, internal(err)
	}
	return &dentalv1.GetServerSettingsResponse{Settings: settings}, nil
}

func (s *AdminService) UpdateServerSettings(ctx context.Context, req *dentalv1.UpdateServerSettingsRequest) (*dentalv1.UpdateServerSettingsResponse, error) {
	settings, err := scanServerSettings(s.d.DB.QueryRow(ctx, `
		UPDATE server_settings SET offline_access = $1::bigint * interval '1 second',
		                           session_ttl = $2::bigint * interval '1 second', updated_at = $3
		RETURNING `+serverSettingsFields,
		req.GetOfflineAccess().GetSeconds(), req.GetSessionTtl().GetSeconds(), s.d.Now()))
	if err != nil {
		return nil, internal(err)
	}
	return &dentalv1.UpdateServerSettingsResponse{Settings: settings}, nil
}

func (s *AdminService) SetInstallationOfflineAccess(ctx context.Context, req *dentalv1.SetInstallationOfflineAccessRequest) (*dentalv1.SetInstallationOfflineAccessResponse, error) {
	id, ok := toUUID(req.GetInstallationId())
	if !ok {
		return nil, fail(connect.CodeInvalidArgument, reasonInvalidArgument)
	}
	// Whole seconds; NULL makes it follow the server-wide value.
	var override pgtype.Int8
	if req.GetOfflineAccess() != nil {
		override = pgtype.Int8{Int64: req.GetOfflineAccess().GetSeconds(), Valid: true}
	}
	var offlineSeconds int64
	var overrideSeconds pgtype.Int8
	err := s.d.DB.QueryRow(ctx, `
		UPDATE installations i SET offline_access = $2::bigint * interval '1 second'
		WHERE id = $1
		RETURNING extract(epoch FROM `+offlineAccess+`)::bigint, extract(epoch FROM i.offline_access)::bigint`,
		id, override,
	).Scan(&offlineSeconds, &overrideSeconds)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fail(connect.CodeNotFound, reasonInstallationNotFound)
	}
	if err != nil {
		return nil, internal(err)
	}
	res := &dentalv1.SetInstallationOfflineAccessResponse{}
	res.OfflineAccess, res.OfflineAccessOverride = offlineAccessDurations(offlineSeconds, overrideSeconds)
	return res, nil
}

// offlineAccessDurations gives an installation's offline access in effect and its own
// override (nil when it follows the server-wide value), from seconds read with offlineAccess.
func offlineAccessDurations(offlineSeconds int64, overrideSeconds pgtype.Int8) (*durationpb.Duration, *durationpb.Duration) {
	var override *durationpb.Duration
	if overrideSeconds.Valid {
		override = durationpb.New(time.Duration(overrideSeconds.Int64) * time.Second)
	}
	return durationpb.New(time.Duration(offlineSeconds) * time.Second), override
}
