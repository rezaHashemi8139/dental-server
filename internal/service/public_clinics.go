package service

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PublicClinicsPattern is the path of PublicClinicsHandler. Plain HTTP with JSON rather
// than an RPC: the public website (../dental-web) reads it while it is built.
const PublicClinicsPattern = "GET /public/clinics"

// publicClinic is what anyone may see of a clinic. Nothing else of a clinic belongs here:
// not its license number, members, subscription or patients, and of its owner only the name.
type publicClinic struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// The owner's full name.
	Owner    string `json:"owner,omitempty"`
	Phone    string `json:"phone"`
	Province string `json:"province"`
	City     string `json:"city"`
	Address  string `json:"address"`
	// Both left out for clinics registered before locations existed.
	Latitude  *float64 `json:"latitude,omitempty"`
	Longitude *float64 `json:"longitude,omitempty"`
}

// PublicClinicsHandler lists the clinics whose owner agreed to it (InstallationService.SetWebsiteListing),
// by name, to anyone: no session is needed. It
// answers 503 while the database is not ready (notReady returns non-nil).
func PublicClinicsHandler(db *pgxpool.Pool, notReady func() error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if notReady() != nil {
			http.Error(w, reasonUnavailable, http.StatusServiceUnavailable)
			return
		}
		rows, err := db.Query(r.Context(), `
			SELECT c.id, c.name, o.full_name, c.phone, coalesce(pr.name, ''), c.city, c.address, c.latitude, c.longitude
			FROM clinics c JOIN users o ON o.id = c.owner_id LEFT JOIN provinces pr ON pr.id = c.province_id
			WHERE c.website_listed_at IS NOT NULL
			ORDER BY c.name, c.id`)
		if err != nil {
			publicClinicsFailed(w, err)
			return
		}
		clinics, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (publicClinic, error) {
			var id pgtype.UUID
			var c publicClinic
			err := row.Scan(&id, &c.Name, &c.Owner, &c.Phone, &c.Province, &c.City, &c.Address, &c.Latitude, &c.Longitude)
			c.ID = id.String()
			return c, err
		})
		if err != nil {
			publicClinicsFailed(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]any{"clinics": clinics})
	})
}

func publicClinicsFailed(w http.ResponseWriter, err error) {
	slog.Error("list public clinics", "error", err)
	http.Error(w, reasonInternal, http.StatusInternalServerError)
}
