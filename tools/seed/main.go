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
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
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
	dryRun                                                 bool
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
	if err := flags.Parse(args); err != nil {
		return o, err
	}
	if flags.NArg() > 0 {
		return o, fmt.Errorf("unexpected arguments: %v", flags.Args())
	}
	if !licensePattern.MatchString(o.license) || len(o.license) > maxLicenseLength {
		return o, fmt.Errorf("-clinic-license must be 3-%d letters, digits, '.', '/' or '-'", maxLicenseLength)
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
	password   *testPassword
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
	ds, err := loadDataset()
	if err != nil {
		return err
	}
	s := &seeder{
		ds: ds, license: o.license, appVersion: o.appVersion, now: time.Now(),
		c: newClient(baseURL, o.appVersion), people: people{}, out: out,
	}
	if o.dryRun {
		return s.dryRun(ctx)
	}
	if s.password, err = preparePassword(o.passwordFile, o.passwordDir, o.license, s.now); err != nil {
		return err
	}
	err = s.seed(ctx)
	if isReason(err, connect.CodeFailedPrecondition, "update_required") {
		return fmt.Errorf("%w: the server requires a newer desktop app version; pass it with -app-version", err)
	}
	return err
}

func (s *seeder) seed(ctx context.Context) (err error) {
	cityID, err := s.cityID(ctx)
	if err != nil {
		return err
	}
	installation, err := s.register(ctx, clinicInfo(s.ds, s.license, cityID))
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
	if len(have.types) == 0 {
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
	if s.password.path != "" && s.password.written {
		fmt.Fprintf(s.out, "The test password of these accounts was written to %s (it is not printed).\n", s.password.path)
	} else {
		fmt.Fprintln(s.out, "The accounts use the password from -password-file.")
	}
}

func (s *seeder) printAccounts() {
	fmt.Fprintln(s.out, "Accounts (username: role to give on the desktop app):")
	for _, a := range s.ds.Accounts {
		username := accountUsername(s.license, a.Key)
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
	s.printAccounts()
	return nil
}

// placeholderPlan is the plan with placeholder accounts and one placeholder
// treatment type, and every request message it leads to.
func (s *seeder) placeholderPlan(cityID uint32) (*records, []proto.Message) {
	for _, a := range s.ds.Accounts {
		s.people[a.Key] = stableID(s.license, "placeholder-account", a.Key)
	}
	placeholderType := &dentalv1.TreatmentType{Id: stableID(s.license, "placeholder-type", "1"), Name: "placeholder", Active: true}
	planned := newPlanner(s.ds, s.license, s.now, s.people, []*dentalv1.TreatmentType{placeholderType}).build()

	examplePassword := "Placeholder1"
	clinic := clinicInfo(s.ds, s.license, cityID)
	owner := s.ds.account(ownerKey)
	messages := []proto.Message{
		&dentalv1.RegisterRequest{
			Machine: machineInfo(s.license, s.appVersion),
			Target:  &dentalv1.RegisterRequest_Clinic{Clinic: clinic},
			Owner: &dentalv1.RegisterRequest_NewOwner{NewOwner: &dentalv1.NewOwner{
				Username: accountUsername(s.license, ownerKey), Password: examplePassword, FullName: owner.FullName,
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
				Username: accountUsername(s.license, a.Key), Password: examplePassword, FullName: a.FullName,
				Identity: s.accountIdentity(a.Key), Phone: a.Phone, Email: a.Email,
			})
		}
	}
	for _, request := range pushRequests(planned) {
		messages = append(messages, request)
	}
	return planned, messages
}

func countVersions(chains []alertChain) int {
	n := 0
	for _, c := range chains {
		n += len(c.versions)
	}
	return n
}
