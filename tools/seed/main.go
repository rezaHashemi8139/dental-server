// Command seed fills a LOCAL development server with invented test data through
// the server's own API, so the data obeys the same rules as real use and reaches
// the desktop app by sync: one test clinic, its owner and staff accounts, patients
// with medical alerts, treatments and appointments.
//
// It is a separate program, never part of the server binary (scripts/build.ps1
// builds only the root package). It refuses any server that is not on this computer.
//
//	go run ./tools/seed -dry-run
//	go run ./tools/seed -password-dir <folder outside every Git repository>
//	go run ./tools/seed -password-file <the file the first run wrote>
//
// Running it again creates only what is missing: ids are derived from the clinic
// license. The dataset and its purpose are described in dataset.json.
//
// A demo clinic is built from a demo dataset file kept outside every repository,
// with a DEMO- license, per-account passwords in an accounts file, and a check
// that nothing it would create is already on the server:
//
//	go run ./tools/seed -dataset <demo file> -clinic-license DEMO-0001 -taken-list <file> -dry-run
//	go run ./tools/seed -dataset <demo file> -clinic-license DEMO-0001 -taken-list <file> -accounts-file <file>
//	go run ./tools/seed -dataset <demo file> -clinic-license DEMO-0001 -accounts-file <file> -move-appointments
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	dentalv1 "dental-server/gen/dental/v1"
)

const (
	defaultServer     = "http://localhost:8080"
	defaultLicense    = "QA-SEED-001"
	defaultAppVersion = "0.1.0"
	// Usernames are "<license>.<account key>", at most 32 characters.
	maxLicenseLength = 20
	// The deactivation at the end still runs when the run itself was cancelled.
	cleanupTimeout = 30 * time.Second
)

// The server's rule for license numbers (ClinicInfo.license_number).
var licensePattern = regexp.MustCompile(`^[A-Za-z0-9./-]{3,32}$`)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "seed:", err)
		os.Exit(1)
	}
}

type options struct {
	server, license, passwordFile, passwordDir, appVersion string
	dataset, accountsFile, takenList                       string
	dryRun, moveAppointments                               bool
}

func parseOptions(args []string) (options, error) {
	var o options
	flags := flag.NewFlagSet("seed", flag.ContinueOnError)
	flags.StringVar(&o.server, "server", defaultServer, "the local development server (plain HTTP/2, PLAIN_HTTP=true)")
	flags.StringVar(&o.license, "clinic-license", defaultLicense, "license number of the test clinic; also derives every id, code and username")
	flags.BoolVar(&o.dryRun, "dry-run", false, "build and check the data, change nothing (only reads the city list)")
	flags.StringVar(&o.passwordFile, "password-file", "", "file with the test password of an earlier run (first line)")
	flags.StringVar(&o.passwordDir, "password-dir", "", "folder outside every Git repository where a new test password is written")
	flags.StringVar(&o.appVersion, "app-version", defaultAppVersion, "desktop app version to present (the server refuses versions it requires updated)")
	flags.StringVar(&o.dataset, "dataset", "", "dataset file (kept outside every Git repository); empty for the built-in QA dataset")
	flags.StringVar(&o.accountsFile, "accounts-file", "", "demo datasets: the file outside every Git repository that holds each account's password (written and read only by this tool)")
	flags.StringVar(&o.takenList, "taken-list", "", "demo datasets: file of the usernames, medical codes and identity codes already on the server, one per line; any match stops the run")
	flags.BoolVar(&o.moveAppointments, "move-appointments", false, "demo datasets: move the clinic's listed appointments so that day 0 is today; creates nothing")
	if err := flags.Parse(args); err != nil {
		return o, err
	}
	if flags.NArg() > 0 {
		return o, fmt.Errorf("unexpected arguments: %v", flags.Args())
	}
	if !licensePattern.MatchString(o.license) || len(o.license) > maxLicenseLength {
		return o, fmt.Errorf("-clinic-license must be 3-%d letters, digits, '.', '/' or '-'", maxLicenseLength)
	}
	if o.dryRun && o.moveAppointments {
		return o, errors.New("-move-appointments changes the server; it has no dry run")
	}
	return o, nil
}

type summary struct {
	accountsCreated, membersAdded, accountsSignedUp int
	accepted, rejected                              int
}

type seeder struct {
	ds         *dataset
	license    string
	appVersion string
	now        time.Time
	c          *client
	creds      credentials
	people     people
	summary    summary
	out        io.Writer
}

func run(ctx context.Context, args []string, out io.Writer) error {
	o, err := parseOptions(args)
	if err != nil {
		return err
	}
	baseURL, err := localServerURL(o.server)
	if err != nil {
		return err
	}
	ds, err := loadDataset(o.dataset)
	if err != nil {
		return err
	}
	if err := checkLicenseFitsDataset(ds, o.license); err != nil {
		return err
	}
	s := &seeder{
		ds: ds, license: o.license, appVersion: o.appVersion, now: time.Now(),
		c: newClient(baseURL, o.appVersion), people: people{}, out: out,
	}
	if ds.isDemo() {
		err = s.runDemo(ctx, o)
	} else {
		err = s.runQA(ctx, o)
	}
	if isReason(err, connect.CodeFailedPrecondition, "update_required") {
		return fmt.Errorf("%w: the server requires a newer desktop app version; pass it with -app-version", err)
	}
	return err
}

// runQA is the QA dataset's run, as it always was.
func (s *seeder) runQA(ctx context.Context, o options) error {
	if o.accountsFile != "" || o.takenList != "" || o.moveAppointments {
		return errors.New("-accounts-file, -taken-list and -move-appointments are for demo datasets only")
	}
	if o.dryRun {
		return s.dryRun(ctx)
	}
	password, err := preparePassword(o.passwordFile, o.passwordDir, o.license, s.now)
	if err != nil {
		return err
	}
	s.creds = password
	return s.seed(ctx)
}

// runDemo checks a demo run before anything is sent: the dataset file is outside
// every repository (SEC D8), the generated codes are sound and none is a QA
// clinic's (D1, D2, D4), and nothing is already on the server (N-3); a first run
// needs -taken-list for that.
func (s *seeder) runDemo(ctx context.Context, o options) error {
	if o.passwordFile != "" || o.passwordDir != "" {
		return errors.New("a demo dataset uses -accounts-file, not -password-file or -password-dir")
	}
	if dir, err := filepath.Abs(filepath.Dir(o.dataset)); err != nil {
		return err
	} else if repo := gitWorkTree(dir); repo != "" {
		return fmt.Errorf("the demo dataset is inside the Git repository %s: keep it outside every repository (SEC D8)", repo)
	}
	if err := s.checkDemoCodes(); err != nil {
		return err
	}
	var taken map[string]bool
	if o.takenList != "" {
		var err error
		if taken, err = readTakenList(o.takenList); err != nil {
			return err
		}
		if err := s.checkTaken(taken); err != nil {
			return err
		}
		fmt.Fprintf(s.out, "None of the run's usernames, medical codes or identity codes is in -taken-list (%d entries).\n", len(taken))
	}
	if o.dryRun {
		if taken == nil {
			return errors.New("a demo dry run needs -taken-list, to stop on a username or medical-code conflict (SEC N-3)")
		}
		return s.dryRun(ctx)
	}
	if o.accountsFile == "" {
		return errors.New("a demo dataset needs -accounts-file (D-051)")
	}
	accounts, err := openAccountsFile(o.accountsFile, s.ds, s.username)
	if err != nil {
		return err
	}
	s.creds = accounts
	if o.moveAppointments {
		return s.moveAppointments(ctx)
	}
	if !accounts.exists() && taken == nil {
		return errors.New("the first demo run (no accounts file yet) needs -taken-list, to stop on a conflict before anything is created (SEC N-3)")
	}
	return s.seed(ctx)
}

func (s *seeder) seed(ctx context.Context) (err error) {
	cityID, err := s.cityID(ctx)
	if err != nil {
		return err
	}
	installation, err := s.register(ctx, clinicInfo(s.ds, s.license, cityID), false)
	if err != nil {
		return err
	}
	login, err := s.login(ctx, installation)
	if err != nil {
		return err
	}
	// Free the device slot and end the session whatever happens next.
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if deactivateErr := s.deactivate(cleanupCtx); deactivateErr != nil {
			err = errors.Join(err, fmt.Errorf("deactivate the seed installation: %w", deactivateErr))
			return
		}
		fmt.Fprintln(s.out, "Deactivated the seed installation (its device slot is free again).")
	}()

	if err := s.ensureAccounts(ctx, login.GetUser().GetId()); err != nil {
		return err
	}
	have, err := s.pullAll(ctx)
	if err != nil {
		return err
	}
	if s.ds.isDemo() {
		if missing := missingTypeNames(s.ds, have.types); len(missing) > 0 {
			return fmt.Errorf("the server has no active treatment type named: %s. Add them in the admin panel "+
				"(demo-content.md section 5) and run again; no patient record was sent yet", strings.Join(missing, ", "))
		}
	} else if len(have.types) == 0 {
		fmt.Fprintln(s.out, "Note: the server has no treatment types, so no treatments are sent. "+
			"Add some in the admin panel and run again.")
	}
	planned := newPlanner(s.ds, s.license, s.now, s.people, have.types).build()
	if err := s.push(ctx, pushRequests(missing(planned, have))); err != nil {
		return err
	}

	final, err := s.pullAll(ctx)
	if err != nil {
		return err
	}
	s.report(final)
	return nil
}

// cityID finds the clinic's city in the server's list (read-only, no login).
func (s *seeder) cityID(ctx context.Context) (uint32, error) {
	res, err := s.c.installation.ListCities(ctx, &dentalv1.ListCitiesRequest{})
	if err != nil {
		return 0, fmt.Errorf("list cities: %w", err)
	}
	for _, province := range res.GetProvinces() {
		if province.GetName() != s.ds.Clinic.ProvinceName {
			continue
		}
		for _, city := range province.GetCities() {
			if city.GetName() == s.ds.Clinic.CityName {
				return city.GetId(), nil
			}
		}
	}
	return 0, errors.New("the clinic's city (dataset.json clinic.cityName) is not in the server's city list")
}

func clinicInfo(ds *dataset, license string, cityID uint32) *dentalv1.ClinicInfo {
	return &dentalv1.ClinicInfo{
		Name:          ds.Clinic.Name,
		LicenseNumber: license,
		Phone:         ds.Clinic.Phone,
		CityId:        cityID,
		Address:       ds.Clinic.Address,
		PostalCode:    ds.Clinic.PostalCode,
		Location:      &dentalv1.GeoLocation{Latitude: ds.Clinic.Latitude, Longitude: ds.Clinic.Longitude},
	}
}

func (s *seeder) report(final *onServer) {
	fmt.Fprintln(s.out, "")
	fmt.Fprintf(s.out, "Accounts: %d created, %d added to the clinic, %d signed up.\n",
		s.summary.accountsCreated, s.summary.membersAdded, s.summary.accountsSignedUp)
	fmt.Fprintf(s.out, "Records sent: %d accepted, %d rejected.\n", s.summary.accepted, s.summary.rejected)
	fmt.Fprintf(s.out, "The clinic %s now has on the server: %d patients, %d medical alerts, %d treatments, %d appointments "+
		"(not counting deleted ones), and %d treatment types are on offer.\n",
		s.license, len(final.patients), final.liveAlerts, final.liveTreatments, final.liveAppointments, len(final.types))
	s.printAccounts()
	fmt.Fprintln(s.out, s.creds.reportLine())
}

func (s *seeder) printAccounts() {
	fmt.Fprintln(s.out, "Accounts (username: role to give on the desktop app):")
	for _, a := range s.ds.Accounts {
		username := s.username(a.Key)
		if !a.SignUp {
			username = "(no username: cannot log in)"
		}
		fmt.Fprintf(s.out, "  %s %s: %s\n", a.Key, username, a.DesktopRole)
	}
}

// dryRun builds every request a real run would send, with placeholder ids for
// what only the server can give (accounts, treatment types), checks them against
// the protos' validation rules, and prints what would be created. It changes
// nothing; it only reads the city list, and goes on without it.
func (s *seeder) dryRun(ctx context.Context) error {
	fmt.Fprintf(s.out, "Dry run for clinic %s: nothing is changed on the server.\n", s.license)
	cityID, err := s.cityID(ctx)
	if err != nil {
		fmt.Fprintf(s.out, "Could not check the city on the server (%v); a placeholder city is used.\n", err)
		cityID = 1
	} else {
		fmt.Fprintf(s.out, "City found on the server: id %d.\n", cityID)
	}

	planned, messages := s.placeholderPlan(cityID)
	for _, m := range messages {
		if err := protovalidate.Validate(m); err != nil {
			return fmt.Errorf("the dataset breaks a server rule in %T: %w", m, err)
		}
	}
	fmt.Fprintf(s.out, "All %d requests pass the server's validation rules.\n", len(messages))
	fmt.Fprintf(s.out, "Would create, at most (a real run skips what exists): %d patients, %d medical alerts (%d versions), "+
		"%d treatments (with the server's treatment types), %d appointments, in %d push requests.\n",
		len(planned.patients), len(planned.alerts), countVersions(planned.alerts), len(planned.treatments),
		len(planned.appointments), len(pushRequests(planned)))
	if s.ds.isDemo() {
		fmt.Fprintf(s.out, "Computer name of the seed installation: %s.\n", s.hostname())
		fmt.Fprintf(s.out, "No identity, medical code or username equals one of the QA clinics %s and %s.\n", defaultLicense, qaSecondLicense)
		fmt.Fprintln(s.out, "The server must have these active treatment types (a real run stops if one is missing):")
		for _, name := range treatmentTypeNames(s.ds) {
			fmt.Fprintf(s.out, "  %s\n", name)
		}
	}
	s.printAccounts()
	return nil
}

// placeholderPlan is the plan with placeholder accounts and placeholder treatment
// types (one, or one per name a demo dataset uses), and every request message it leads to.
func (s *seeder) placeholderPlan(cityID uint32) (*records, []proto.Message) {
	for _, a := range s.ds.Accounts {
		s.people[a.Key] = stableID(s.license, "placeholder-account", a.Key)
	}
	types := []*dentalv1.TreatmentType{{Id: stableID(s.license, "placeholder-type", "1"), Name: "placeholder", Active: true}}
	if s.ds.isDemo() {
		types = nil
		for _, name := range treatmentTypeNames(s.ds) {
			types = append(types, &dentalv1.TreatmentType{Id: stableID(s.license, "placeholder-type", name), Name: name, Active: true})
		}
	}
	planned := newPlanner(s.ds, s.license, s.now, s.people, types).build()

	examplePassword := "Placeholder1"
	clinic := clinicInfo(s.ds, s.license, cityID)
	owner := s.ds.account(ownerKey)
	messages := []proto.Message{
		&dentalv1.RegisterRequest{
			Machine: machineInfo(s.license, s.hostname(), s.appVersion),
			Target:  &dentalv1.RegisterRequest_Clinic{Clinic: clinic},
			Owner: &dentalv1.RegisterRequest_NewOwner{NewOwner: &dentalv1.NewOwner{
				Username: s.username(ownerKey), Password: examplePassword, FullName: owner.FullName,
				Phone: owner.Phone, Identity: s.ownerIdentity(), Email: owner.Email,
			}},
		},
	}
	for _, a := range s.ds.Accounts {
		create := &dentalv1.CreateUserRequest{
			Identity: s.accountIdentity(a.Key), FullName: a.FullName, Phone: a.Phone, Email: a.Email,
			IsDoctor: a.IsDoctor, BirthDate: birthDate(a, s.now),
		}
		if a.IsDoctor {
			create.MedicalCode = medicalCode(s.license, a.Key)
		}
		messages = append(messages, create)
		if a.SignUp {
			messages = append(messages, &dentalv1.SignUpRequest{
				Username: s.username(a.Key), Password: examplePassword, FullName: a.FullName,
				Identity: s.accountIdentity(a.Key), Phone: a.Phone, Email: a.Email,
			})
		}
	}
	for _, request := range pushRequests(planned) {
		messages = append(messages, request)
	}
	return planned, messages
}

// moveAppointments moves the demo clinic's listed appointments so that day 0 of
// the dataset is today (D-052): it logs in as the owner from the accounts file,
// finds the accounts without creating any, and sends again only the listed
// appointments that are not where today's plan puts them. Nothing else is created
// or changed; treatments keep their dates.
func (s *seeder) moveAppointments(ctx context.Context) (err error) {
	cityID, err := s.cityID(ctx)
	if err != nil {
		return err
	}
	installation, err := s.register(ctx, clinicInfo(s.ds, s.license, cityID), true)
	if err != nil {
		return err
	}
	login, err := s.login(ctx, installation)
	if err != nil {
		return err
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if deactivateErr := s.deactivate(cleanupCtx); deactivateErr != nil {
			err = errors.Join(err, fmt.Errorf("deactivate the seed installation: %w", deactivateErr))
			return
		}
		fmt.Fprintln(s.out, "Deactivated the seed installation (its device slot is free again).")
	}()

	if err := s.findAccounts(ctx, login.GetUser().GetId()); err != nil {
		return err
	}
	have, err := s.pullAll(ctx)
	if err != nil {
		return err
	}
	planned := newPlanner(s.ds, s.license, s.now, s.people, have.types).build()
	moves, inPlace, absent := appointmentsToMove(planned.appointments, have.appointmentRecords, s.now)
	if err := s.push(ctx, pushRequests(&records{appointments: moves})); err != nil {
		return err
	}
	today := s.now.In(clinicTime).Format(time.DateOnly)
	fmt.Fprintf(s.out, "Appointments of clinic %s for %s: %d moved, %d already in place, %d not on the server "+
		"(run the seed without -move-appointments to create them); %d rejected.\n",
		s.license, today, len(moves)-s.summary.rejected, inPlace, absent, s.summary.rejected)
	return nil
}

// findAccounts looks up every account of the dataset by its identity code; each
// must exist and be a member of the clinic. It creates and changes nothing.
func (s *seeder) findAccounts(ctx context.Context, ownerID []byte) error {
	s.people[ownerKey] = ownerID
	listed, err := s.c.member.ListMembers(ctx, &dentalv1.ListMembersRequest{IncludeEnded: true})
	if err != nil {
		return fmt.Errorf("list members: %w", err)
	}
	members := map[string]bool{}
	for _, m := range listed.GetMembers() {
		members[key(m.GetUser().GetId())] = true
	}
	for _, a := range s.ds.Accounts {
		if a.Key == ownerKey {
			continue
		}
		found, err := s.c.member.FindUser(ctx, &dentalv1.FindUserRequest{Identity: s.accountIdentity(a.Key)})
		if err != nil {
			return fmt.Errorf("find the account %s (run the seed without -move-appointments first): %w", a.Key, err)
		}
		if !members[key(found.GetUser().GetId())] {
			return fmt.Errorf("the account %s is not a member of clinic %s: stopped", a.Key, s.license)
		}
		s.people[a.Key] = found.GetUser().GetId()
	}
	return nil
}

func countVersions(chains []alertChain) int {
	n := 0
	for _, c := range chains {
		n += len(c.versions)
	}
	return n
}
