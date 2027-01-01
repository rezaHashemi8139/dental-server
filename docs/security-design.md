# Security design: local database keys

Each installation of the desktop app keeps the clinic's data in a local SQLCipher
database. Its key never stays on disk in a usable form: it comes from this
server at login and is rotated on every online login. Patient records (not
financial data) are also synced to this server; see "Patient records" below.

The API contract is in `proto/dental/v1/` — the comments there are the reference
for message formats and the crypto scheme.

## Pieces

| Where | What |
|---|---|
| Server (PostgreSQL) | users (+ identity: one unique identification code, e.g. a national ID; no nationality), clinics (+ unique license number, owner), installations (+ machine info, clinic), clinic membership + admin flag, subscriptions of clinic owners, database keys (encrypted with `KEY_ENCRYPTION_KEY`), sessions; administrators and their sessions, kept apart from users; patients, the state of their teeth, their treatments, appointments and the versions of their medical alerts (never financial data), and the logs of who viewed a patient's history or, in the admin panel, their medical alerts |
| Desktop app (Rust) | installation id + secret (DPAPI), per-user offline vault, roles and permissions (inside the encrypted local DB) |
| Both | server Ed25519 public key built into the app, to verify offline grants |

## First start

1. App generates nothing secret yet; it collects `MachineInfo` (MachineGuid hash, hostname, OS, CPU, RAM, MAC addresses).
2. The user fills in either a new clinic (name, unique license number, phone, city from
   `InstallationService.ListCities`, address, map location) and its owner — a new account (with a unique identification code, e.g. a national ID
   or any other official code) or an existing one (username + password; the identity only if
   none is on file) — or the license number of an existing clinic and its owner's
   credentials, to add another installation to it. Alternatively the person logs in (or signs
   up) first: `InstallationService.ListMyClinics`, proven with the password like the existing
   owner, lists the clinics they own or administer, and they pick the clinic this computer
   belongs to (only its owner may) or add a new one. The app keeps the password in memory
   only until the first login.
3. `InstallationService.Register` → `installation_id` + `installation_secret`. The owner is
   already a member and admin of the clinic.
4. App stores both, the secret encrypted with DPAPI.

Registering needs no subscription, but logging in does (below). An owner registering their
first clinic who never had a subscription gets a free plan at once, without asking, if one is
on sale and its purchase limit allows; they can upgrade later.

## Accounts, clinics and subscriptions

- An account belongs to a person, unique by identity across the whole system. Any clinic
  member can create one for someone (`MemberService.CreateUser`; if the person already has
  an account, that one is returned). It has no username or password, as if its person had
  not signed up, so it cannot log in. Accounts get credentials only through sign-up
  (`AuthService.SignUp`): signing up with the same identification code registers that
  account, keeping its id, so its memberships, doctor flag and birth date stay; the
  person's typed name, phone and email replace the clinic's. Sign-up checks no proof of
  identity and asks for no code, so whoever first signs up with an identification code
  gets the account a clinic created for it, with its memberships. Logging in still needs
  an installation of the clinic (`AuthService.Login`).
- Membership is per clinic: a member may log in on every installation of the clinic. Any
  member may add an account to the clinic; only an admin may make it an admin or change a
  member.
- A membership is never deleted when someone stops working at a clinic: its employment is
  ended, by the owner (`MemberService.EndEmployment`) or the member themself
  (`EndMyEmployment`), and only the owner restarts it (`RestartEmployment`). Only active
  members may log in (`employment_ended` otherwise) or use a session there: the session
  check requires an active membership, and ending one also revokes the member's sessions
  on every installation of that clinic, in the same transaction. Their account and their
  other clinics are untouched. A computer offline keeps letting them in only until its
  offline grant expires. Every start and end is kept in `employment_events`, written in
  the same transaction as the change; a database trigger refuses to update or delete an
  event, except what a foreign key does when the clinic or an account is deleted.
- The
  server also keeps which accounts are doctors (`users.is_doctor`), set by a clinic admin for
  their members (`MemberService.SetMemberDoctor`) or from the admin panel
  (`AdminService.SetUserDoctor`); only doctors are offered as who performed a treatment.
  An account becomes a doctor only with a medical council code on file
  (`users.medical_code`, unique ignoring case); a clinic may fill in a missing one but
  never replace it, since the code belongs to the account; only a system administrator
  corrects it. Doctors from before this rule keep the flag without a code.
  Other roles (secretary...) stay in the local database.
- Only the clinic owner buys a subscription: in the app (`BillingService`) or from the admin
  panel. It limits how many clinics the owner may have and how many active installations each
  clinic may have; when there are more, the oldest ones are covered.
- Device slots: an installation is active (holds a slot) while it is not revoked, not
  deactivated by the owner, and its access has not expired (`activeInstallation` in
  `internal/service/subscription.go`). Its access lasts until its latest offline grant ends
  (`installations.access_expires_at`, raised on every login), so a computer that stops
  connecting frees its slot only once it can no longer open its database offline: a slot is
  never given to another computer while this one still works. A computer whose access expired
  gets back in only while a slot is free; it never pushes out an active one. Registering a
  computer fails when no slot is free. The owner frees a computer's slot from that computer
  (`InstallationService.Deactivate`, `installations.deactivated_at`): it then fails like a
  revoked one, and the app wipes its local data.
- In the app, the owner transfers the quoted amount to an account listed in the admin panel and
  reports it; an administrator checks the bank statement and approves the payment, which adds
  the subscription, or rejects it. The price and limits are fixed when the payment is reported.
  With nothing to pay (a free plan, or an upgrade whose credit covers the price) the
  subscription starts at once, without an administrator. Each plan can limit how many times an
  owner buys it in the app (e.g. a free trial once); selling from the admin panel is not limited.
- Without a subscription that covers the clinic and installation, nobody can use the owner's
  clinics: other members' logins fail, sessions stop working at once, and offline grants never
  last past the end of the paid time. The owner still logs in, to a billing-only session that
  can only call `BillingService`, and gets neither the database keys nor an offline grant, so
  the clinic's data stays closed until the payment is approved and they log in again.
- Administrators (`AdminService`) have their own accounts and sessions. A user session never
  works on the admin panel and an admin session never works anywhere else. The first
  administrator is created on the server with `dental-server create-admin`.
- An admin session is proven by two things on every call: a JWT (HS256, signed with
  `ADMIN_TOKEN_KEY`) in the `dental_admin_token` cookie — HttpOnly, Secure, SameSite=Strict,
  sent only to `AdminService` paths, so scripts in the page cannot steal it — and the session's
  CSRF token in the `X-CSRF-Token` header, which another site cannot know (stored only as a
  SHA-256 hash). The JWT names its `admin_sessions` row, which is checked on every call, so
  logging out or disabling the administrator ends the session at once, before the JWT expires.

## Keys on the server

- Each local-database key is stored wrapped with AES-256-GCM under `KEY_ENCRYPTION_KEY`, bound
  to its installation id, so a copy of the database (a dump, a backup, a SQL injection) reveals
  nothing without that key, and a key cannot be moved to another installation.
- The wrapped value names the key-encryption key that wrapped it (a 4-byte id), so that key can
  be replaced: `PREVIOUS_KEY_ENCRYPTION_KEYS` still unwrap, `dental-server rewrap-keys` moves
  every stored key to the new one, then the old one is removed (README, "Replacing KEY_ENCRYPTION_KEY").
- Secrets can be read from files (`NAME_FILE`) rather than environment variables.
- Only HTTPS (TLS 1.2+) is served unless `PLAIN_HTTP=true` is set on purpose (development, or
  behind a reverse proxy that serves HTTPS).

## Password guessing

The keys are only handed out for a correct password, so guessing is limited (in memory, per
server process): after 10 wrong passwords for an account, or 50 wrong passwords or installation
secrets from one address, within 15 minutes, every call that checks a password fails with
`too_many_attempts` until those 15 minutes have passed. A correct password clears the account's
count. Behind a reverse proxy, `CLIENT_IP_HEADER` names the header with the client's address.

Login is also locked per installation, in the database (a restart does not clear it) and
in server time: on the 10th wrong password in a row there, for any accounts, Login on that
installation fails with `installation_locked` for 5 minutes, without checking or counting
attempts; each further lock lasts twice the one before, up to 24 hours. A successful
Login there clears it all. `InstallationService.GetLoginLockout` (proven with the
installation secret) says until when it is locked. The desktop app applies the same rule
locally, for offline logins.

## Online login

1. App makes a one-time X25519 key pair and calls `AuthService.Login` with
   installation id + secret, username + password and the public key.
2. Server checks the secret, the password, membership of the installation's clinic and the
   clinic owner's subscription (in force, and covering this clinic and installation).
3. Server returns a session token, the `DatabaseKeys` sealed to the one-time key and
   signed with the server's Ed25519 key (over the installation id, the client's one-time
   public key and the whole box; see `SealedBox` in `crypto.proto`), and a signed `OfflineGrant` (expiry = now + the installation's offline access, but never
   later than the end of the owner's paid time). The session token never outlasts that
   grant either.
   The app checks that signature against the public key built into it and its own
   one-time key before opening the box. TLS already protects the keys, but the signature
   still holds when TLS does not (an intercepting proxy with its own root certificate, a
   plain `http://` address): someone in the middle who swapped the one-time key for their
   own could otherwise read the keys and seal them again to the app, unnoticed.
4. App opens the database (current key, or next key if a previous rotation was not
   confirmed), rekeys to the next key, verifies, then `ConfirmKeyRotation`. The server
   then keeps only the new key; the previous one is gone from it.
5. App updates the offline vault (below) with the new key for every user in it.

## Offline login

Per user who has logged in online on this installation, the app keeps:

- an X25519 key pair; the private key is encrypted with a key derived from the
  user's password (Argon2id), then wrapped with DPAPI;
- the current database key sealed to that user's public key;
- the latest signed `OfflineGrant`.

Because database keys are sealed to *public* keys, a rotation by one user updates
every other user's copy without knowing their passwords.

Login without the server: check the database file looks usable without its key
(present, whole pages, encrypted), unlock the private key with the password (a
wrong password fails decryption), verify the grant signature, check it has not
expired, open the database.

The app is "online" only when `HealthService.Check` answers with the database
ready; network access alone is not enough. One watcher in the app checks it
periodically and whenever Windows reports a network change.

### Reconnecting

An offline session keeps the user's password in memory (wiped on drop) so it can
log in online by itself when the server is back. That login rekeys the
already-open database in place, refreshes the vault and confirms the rotation,
exactly like a normal online login, and the user keeps working. If the server
now refuses the user (`not_a_member`, `user_disabled`, `installation_revoked`,
`subscription_inactive`, `clinic_limit_exceeded`, `device_limit_exceeded`, `no_clinic`),
the session ends at once and offline access is removed. A refusal of the password
itself (`invalid_credentials`, `password_change_required`) also ends the offline
session and removes that user's vault entry; an online Login refused with
`password_change_required` removes it too. So after `AdminService.ResetUserPassword`
or a password change elsewhere, the old password keeps working offline on a computer
only until it next reaches the server with it, or until its grant expires.

After every online login the app also calls `MemberService.ListMembers` and
removes the vault entries of users who are no longer members, so access removed
on the server stops working offline too, without waiting for those users to try.

### Clock tampering

- `issued_at` / `expires_at` are server times, signed.
- The app keeps a "latest time seen" in the vault and in the registry, and
  refuses offline login if the clock is earlier than either, or earlier than the
  newest modification time of some Windows system files.

## Colleagues on the local network

Installations of one clinic find each other on the local network and talk directly
(the desktop app's `lan.rs`), without the server. To prove who is logged in where, every
Login and RenewAccess that sends `peer_public_key` (the X25519 key pair the app keeps
in the vault for that user) gets a `SignedPeerCertificate`: clinic, installation, user,
full name, username and that key, expiring with the offline grant, signed with the grant key over
`"dental/peer-certificate/v1" || certificate` so it can never pass for another signature.

Two installations accept each other only with valid certificates of the same clinic,
and derive the channel keys from X25519 with both certified keys, so a copied
certificate is useless without its private key. Announcements on the network carry
only the clinic and installation ids; names travel inside the encrypted channel. The
app stops all of it at logout.

The mobile app (on the same Wi-Fi) checks the same certificates with the built-in
server key and sends a typed password only to the installation whose signed username
matches it case-insensitively. Certificates signed before the username field existed
carry none and never receive a password; they refresh at the next login or renewal.

## Logout

The database is closed and the key is wiped from memory. The next person needs
their own credentials.

An online session whose token the server no longer accepts (revoked, for example by
a password change or reset, or past the session duration, 12 hours by default) ends at once
in the app, like a logout.

Any session, online or offline, also ends at once when the `OfflineGrant` it was opened
with expires: the database keys are valid only until then. The app watches that time
itself, so this works without the server; leaving the app running is not a way around it.
While online, the app renews the grant before it ends with `AuthService.RenewAccess`
(session token, no password; same checks as Login, keys unchanged). That never extends
the session past the session duration from its login: then the user logs in again.

## Offline access

How long a grant lasts is set by administrators in the admin panel:

- server-wide: `AdminService.UpdateServerSettings` (`server_settings.offline_access`),
  48 hours by default;
- for one installation: `AdminService.SetInstallationOfflineAccess`
  (`installations.offline_access`; NULL follows the server-wide value).

Both take 1 hour to 30 days, apply from the next login, and are always cut to the end of
the clinic owner's paid time. Grants already given keep their expiry.

The session duration of the desktop app (how long a `Login` token lasts, never longer
than its grant) is set in the same place: `server_settings.session_ttl`, 12 hours by
default, server-wide only. `SESSION_TTL` on the server sets admin panel sessions only.

## Blocking a stolen computer

Set `installations.revoked_at`: no more logins or keys from the server. Offline
logins keep working until their grant expires, so keep offline access short.

## Public list of clinics

`GET /public/clinics` gives anyone, without a login, the id, name, phone, province, city, address and location, and the owner's full name, of
the clinics whose owner agreed to it, for the public website (`../dental-web`). Nothing else of a clinic is in it: no
license number, members, subscription or patients, and nothing else of the owner. Every clinic starts unlisted. Only its owner can change that, in
the app (`InstallationService.SetWebsiteListing`, also without a subscription); `clinics.website_listed_at` and
`website_listed_by` record the consent, and withdrawing it clears them. The website shows a withdrawal once it reads the
list again.

## Patient records

The desktop app always works on its local database, online or offline. Patients
and their teeth, treatments and appointments are also synced with this server (`SyncService`,
`proto/dental/v1/sync.proto`):

- Every synced row carries a `sync_state` in the local database: `new` (never stored
  by the server), `changed` (waiting to be sent), `synced`, or `rejected` (refused by
  the server; not sent again until it is fixed). Changes made offline wait there and
  are pushed as soon as the session is online.
- **Financial data never leaves the computer.** The API has no field for it, the app
  only reads the tables listed in `SYNCED_TABLES` (src-tauri/src/localdb.rs), and a
  test there fails when a table is added without being declared synced or local-only,
  or when a synced table has a column that looks financial. One exception, named in
  that test: the name of a patient's supplementary insurance, which has no amounts.
- A patient is a person, unique across the system by identification code (`PersonIdentity`). The
  patient id is derived from the identity (SHA-256, see `Patient.id`), so installations
  that add the same person offline agree on the id. Every clinic that sends a patient,
  or records a treatment for them, is linked to them (`clinic_patients`) and receives
  later changes to their details.
- Treatments belong to the clinic that recorded them: only its installations receive
  or change them. Deletions are kept as tombstones, so they sync too. Each treatment keeps
  who performed it (`performed_by`), who recorded it (`recorded_by`, sent by the client:
  the account logged in at the time, offline too) and the installation it was recorded on
  (set by the server from the session that first sends it, with its computer name). Who
  recorded it and where never change after that, and other clinics never see them.
- Appointments (`Appointment`: the patient, when, and optionally the doctor) belong to
  the clinic that booked them, like treatments: only its installations receive or change
  them, cancellations sync as tombstones, and other clinics never see them (they are not
  part of a patient's history). Who booked one (`recorded_by`) is kept as first received.
- Medical alerts (allergies, important medications, conditions, notes; `MedicalAlert`)
  go with their patient: every clinic linked to the patient receives the current version
  of each alert (in Pull and in the patient's history), without who recorded it or where;
  only the admin panel sees older versions and who recorded each one, where and when.
  Versions are never changed or deleted (`medical_alerts`): an edit or a removal is a
  new version, so the full history stays. Each version keeps who recorded it (sent by
  the client, since changes made offline may be pushed in another user's session),
  and, set by the server from the session, the clinic, the installation, the user
  who pushed it and when it arrived. Names are copied at that moment and none of
  these columns has a foreign key, so the history survives deleted accounts, clinics
  and installations. A version the patient recorded in the patient portal has none of them.
- Teeth (`PatientTooth`, table `patient_teeth`: the state of each permanent tooth, findings,
  tilt, depth and notes) go with their patient: every clinic linked to the patient receives
  them and may change them, like the patient's own details. Only the current state is kept,
  with who sent the latest change and from which clinic (`updated_by`, `updated_in`), which
  clinics never see. The tooth id is derived from the patient id and the tooth number
  (SHA-256, see `PatientTooth.id`) and checked by the server. Neither the patient's history
  nor the admin panel shows teeth.
- The latest change wins, record by record (`updated_at`, the client's clock, capped at
  the server's time so a clock running ahead cannot win forever).
- Pull returns changes after a revision (`sync_revision_seq`). Every synced write takes
  its revision inside one global advisory lock, so revisions become visible in order,
  and each Pull reads all its queries in one snapshot (a read-only REPEATABLE READ
  transaction): an installation never skips a change.
- Any member of any clinic can see a patient's history across clinics by identity
  (`PatientService.GetPatientHistory`). Every view is logged in
  `patient_history_views` (who, which clinic and installation, when), in the same
  transaction as the read. Patient consent (an SMS code) is planned before this opens up.
- Administrators can list and search patients in the admin panel (`AdminService.ListPatients`):
  identification code, name, birth date, gender, blood type, phone, landline, email, and how many clinics, treatments
  and current medical alerts each has. `AdminService.GetPatient` shows one patient's medical
  alerts with every version; each such view is logged in `admin_patient_views` (which
  administrator, when) in the same transaction. `AdminService.ListPatientTreatments` shows a
  patient's treatments from every clinic, deleted ones included, with who performed and
  recorded each one, in which clinic and on which installation, but never their notes; each
  such view is logged in `admin_treatment_views` the same way.
  `AdminService.ListPatientAppointments` shows a patient's appointments from every clinic,
  cancelled ones included, with the clinic, the doctor, who booked each one, who sent its
  latest change and on which installation it was booked; each such view is logged in
  `admin_appointment_views` the same way. Addresses and medical notes are never sent to the panel.

## Patient portal

Patients log in to a website of their own (`../dental-patient`, `PatientPortalService`) with their mobile
number and a 6-digit code.

- There is no patient account. A session belongs to the number and shows the patients who have it as their
  phone at that moment, so a family with one number sees all of its members, and a number that a clinic
  changes stops showing the patient at once. Whoever holds the number a clinic entered sees the patient:
  a mistyped number shows them to a stranger. The portal shows names, appointments and the patient's record: details, treatments,
  medical alerts and teeth, with the notes of the staff in them. The number is the only proof, so
  **decide on a second one (e.g. the identification code) before real patients use it**.
- The portal never shows the identification code, nor `Patient.id`, from which the code can be found by trying
  all of them: patients have ids that are valid only in one session (`portalPatientID`). Amounts are never on
  the server.
- Whoever is logged in can also change the patient's personal details (`UpdateDetails`): names, birth date,
  gender, blood type, father's name, landline, email, address and supplementary insurance. Every clinic that
  has the patient receives the change. Not the phone, which is the proof, the identification code, the
  medical notes or the teeth. The change is stored with neither a user nor a clinic
  (`patients.updated_by`, `updated_in`), so it is not taken for one of the staff's, but the earlier values are
  not kept, clinics are not told that the patient made it, and the number of changes is not limited.
- They can also record medical alerts and edit the ones they see, a clinic's too (`SaveMedicalAlert`). They
  cannot remove one, but an edit can lower the severity a clinic gave, or reword its alert until it says nothing:
  every clinic then receives that version, without being told that it is the patient's. The earlier versions
  stay, and the admin panel shows them and that no clinic recorded the new one. At most 20 versions in 24
  hours for one patient.
- The session token is random, in an HttpOnly, Secure, SameSite=Strict cookie sent only to this service;
  the server keeps its SHA-256 (`patient_sessions`). It lasts 7 days and ends at once on logout. It works
  nowhere else, and no other session works here.
- Patients can allow push notifications about their appointments (`internal/service/patient_push.go`). The server
  sends to the address the browser gave, only over HTTPS and only to the push services of the browsers
  (`internal/webpush`), and follows no redirect. A message has the kind of change, the time, the clinic and, if several
  patients have the number, the first name: it shows on a locked phone. It is encrypted for the browser, so the push
  services see that and when a device gets a message, not what it says. It goes to the devices of the number
  the patient has at that moment. At most 10 devices for one number. A device stays until logout, until the push
  service says it is gone, or 90 days after the portal was last opened there with a session: **longer than the session**,
  so somebody else using a device without a logout sees the messages. Endpoints and keys are in the database
  (`patient_push_subscriptions`) as they are, and never in the log.
- Asking for a code and logging in do not reveal whether a patient has the number. Wrong codes are limited
  per number and per address, like passwords.
- **Codes are not sent yet.** `PATIENT_LOGIN_TEST_CODE` is one code for every number, for development only:
  without it nobody can log in, and the server refuses to start with it together with `TLS_CERT_FILE` or
  `CLIENT_IP_HEADER`. Random codes that expire, and a limit on how many are sent, come with the SMS provider.

## Forced updates

The server publishes the current desktop app release from `UPDATES_DIR`
(`internal/releases`): the installer, signed with the release signing key (its
public half is built into the app), and `release.json`. Apps update themselves from
it. Its `minimumVersion` forces an update: `HealthService.Check` reports it, older
apps stop working until they have updated (they remember it, so this holds offline
too), and `AppVersionInterceptor` refuses their calls with `update_required`
(apps send their version in the `Dental-App-Version` header). Each system has a release of its own;
an app that does not name its system in the `Dental-App-Platform` header counts as Windows.

## Speech model

Persian speech becomes text on the clinic's own computer. The model for it is a large separate
download, also from `UPDATES_DIR` (`internal/releases/speech.go`). Its description, with the
version and the hash of every file, is signed with the server's signing key; an app checks the
signature and the hashes before it uses a file. The desktop app's demo mode never reaches the
server: there it downloads a model from Hugging Face whose hashes are built into the app. A new
model is uploaded by an administrator (`AdminService.PublishSpeechModel`), who thereby decides
what runs on the clinics' computers: the server only checks its type.
