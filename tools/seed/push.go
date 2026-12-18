package main

import (
	"context"
	"encoding/hex"
	"fmt"

	dentalv1 "dental-server/gen/dental/v1"
)

// maxPushRecords is the server's limit per SyncService.Push request.
const maxPushRecords = 500

// onServer is what the clinic already has on the server, from a full Pull.
type onServer struct {
	patients     map[string]bool
	treatments   map[string]bool
	appointments map[string]bool
	// The current version id of each alert, by entry id.
	alerts map[string][]byte
	types  []*dentalv1.TreatmentType
	// The server's latest copy of each appointment, by id (for moving them).
	appointmentRecords map[string]*dentalv1.Appointment

	// Counts of what is live (not deleted or removed), for the summary.
	liveTreatments, liveAlerts, liveAppointments int
}

func key(id []byte) string { return hex.EncodeToString(id) }

// pullAll fetches everything the clinic has on the server, page by page.
func (s *seeder) pullAll(ctx context.Context) (*onServer, error) {
	have := &onServer{
		patients: map[string]bool{}, treatments: map[string]bool{}, appointments: map[string]bool{},
		alerts: map[string][]byte{}, appointmentRecords: map[string]*dentalv1.Appointment{},
	}
	deletedTreatments := map[string]bool{}
	deletedAppointments := map[string]bool{}
	removedAlerts := map[string]bool{}
	types := map[string]*dentalv1.TreatmentType{}
	var typeOrder []string

	for since := int64(0); ; {
		res, err := s.c.sync.Pull(ctx, &dentalv1.PullRequest{SinceRevision: since})
		if err != nil {
			return nil, fmt.Errorf("pull: %w", err)
		}
		for _, p := range res.GetPatients() {
			have.patients[key(p.GetId())] = true
		}
		for _, t := range res.GetTreatments() {
			have.treatments[key(t.GetId())] = true
			deletedTreatments[key(t.GetId())] = t.GetDeletedAt() != nil
		}
		for _, a := range res.GetAppointments() {
			have.appointments[key(a.GetId())] = true
			have.appointmentRecords[key(a.GetId())] = a
			deletedAppointments[key(a.GetId())] = a.GetDeletedAt() != nil
		}
		for _, a := range res.GetMedicalAlerts() {
			have.alerts[key(a.GetEntryId())] = a.GetId()
			removedAlerts[key(a.GetEntryId())] = a.GetRemoved()
		}
		for _, t := range res.GetTreatmentTypes() {
			if _, seen := types[key(t.GetId())]; !seen {
				typeOrder = append(typeOrder, key(t.GetId()))
			}
			types[key(t.GetId())] = t
		}
		since = res.GetRevision()
		if !res.GetHasMore() {
			break
		}
	}

	for _, id := range typeOrder {
		have.types = append(have.types, types[id])
	}
	have.liveTreatments = countFalse(deletedTreatments)
	have.liveAppointments = countFalse(deletedAppointments)
	have.liveAlerts = countFalse(removedAlerts)
	return have, nil
}

func countFalse(m map[string]bool) int {
	n := 0
	for _, v := range m {
		if !v {
			n++
		}
	}
	return n
}

// missing keeps the records the server does not have yet, so a second run sends
// nothing twice and never overwrites what was changed since (on a desktop, say).
func missing(r *records, have *onServer) *records {
	out := &records{}
	for _, p := range r.patients {
		if !have.patients[key(p.GetId())] {
			out.patients = append(out.patients, p)
		}
	}
	for _, chain := range r.alerts {
		if versions := missingVersions(chain, have.alerts[key(chain.entryID)]); len(versions) > 0 {
			out.alerts = append(out.alerts, alertChain{patientKey: chain.patientKey, entryID: chain.entryID, versions: versions})
		}
	}
	for _, t := range r.treatments {
		if !have.treatments[key(t.GetId())] {
			out.treatments = append(out.treatments, t)
		}
	}
	for _, a := range r.appointments {
		if !have.appointments[key(a.GetId())] {
			out.appointments = append(out.appointments, a)
		}
	}
	return out
}

// missingVersions are the versions of an alert after the one the server has as
// current. When the current one is not a version of the seed (someone edited the
// alert since), nothing is sent.
func missingVersions(chain alertChain, current []byte) []*dentalv1.MedicalAlert {
	if current == nil {
		return chain.versions
	}
	for i, v := range chain.versions {
		if key(v.GetId()) == key(current) {
			return chain.versions[i+1:]
		}
	}
	return nil
}

// pushRequests splits the records into Push requests in the order the server
// needs: patients first, then each round of alert versions (a version must reach
// the server after the one it replaces), treatments and appointments.
func pushRequests(r *records) []*dentalv1.PushRequest {
	var requests []*dentalv1.PushRequest
	for _, chunk := range chunks(r.patients) {
		requests = append(requests, &dentalv1.PushRequest{Patients: chunk})
	}
	for round := 0; ; round++ {
		var versions []*dentalv1.MedicalAlert
		for _, chain := range r.alerts {
			if round < len(chain.versions) {
				versions = append(versions, chain.versions[round])
			}
		}
		if len(versions) == 0 {
			break
		}
		for _, chunk := range chunks(versions) {
			requests = append(requests, &dentalv1.PushRequest{MedicalAlerts: chunk})
		}
	}
	for _, chunk := range chunks(r.treatments) {
		requests = append(requests, &dentalv1.PushRequest{Treatments: chunk})
	}
	for _, chunk := range chunks(r.appointments) {
		requests = append(requests, &dentalv1.PushRequest{Appointments: chunk})
	}
	return requests
}

func chunks[T any](items []T) [][]T {
	var out [][]T
	for start := 0; start < len(items); start += maxPushRecords {
		out = append(out, items[start:min(start+maxPushRecords, len(items))])
	}
	return out
}

// push sends the requests and reports every record the server rejected.
func (s *seeder) push(ctx context.Context, requests []*dentalv1.PushRequest) error {
	for _, request := range requests {
		res, err := s.c.sync.Push(ctx, request)
		if err != nil {
			return fmt.Errorf("push: %w", err)
		}
		s.summary.accepted += int(res.GetAccepted())
		for _, rejected := range res.GetRejected() {
			s.summary.rejected++
			fmt.Fprintf(s.out, "Rejected by the server: record %s, reason %q\n", key(rejected.GetId()), rejected.GetReason())
		}
	}
	return nil
}
