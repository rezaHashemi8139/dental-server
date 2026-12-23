package main

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"strings"
)

// idNamespace makes the seed's ids differ from any other use of the same hash.
const idNamespace = "dental-seed/v1"

// Prefixes that mark invented codes as fake at a glance (SEC-F-013).
const (
	fakePassportPrefix    = "QATEST"
	fakeMedicalCodePrefix = "QA-"
)

// digest hashes the license (not case-sensitive, like the server's) with a scope
// and a key, so every value the seed derives is the same on every run for the
// same clinic, and different for another clinic license.
func digest(license, scope, key string) [32]byte {
	return sha256.Sum256([]byte(idNamespace + "\x00" + strings.ToUpper(license) + "\x00" + scope + "\x00" + key))
}

// stableID is a 16-byte id for a seeded record (treatment, alert version,
// appointment), shaped like a UUID version 8, the same on every run. Running the
// seed again therefore finds the records it already created instead of adding copies.
func stableID(license, kind, key string) []byte {
	sum := digest(license, kind, key)
	id := make([]byte, 16)
	copy(id, sum[:16])
	id[6] = id[6]&0x0f | 0x80 // version 8
	id[8] = id[8]&0x3f | 0x80 // RFC 4122 variant
	return id
}

// patientID derives a patient's id from their identification code, as the server
// checks it (Patient.id in proto/dental/v1/patient.proto, patientID in
// internal/service/sync.go). It is repeated here because that one is unexported.
func patientID(number string) []byte {
	sum := sha256.Sum256([]byte("dental/patient/v2\x00" + number))
	id := make([]byte, 16)
	copy(id, sum[:16])
	id[6] = id[6]&0x0f | 0x80 // version 8
	id[8] = id[8]&0x3f | 0x80 // RFC 4122 variant
	return id
}

// nationalCode is an invented 10-digit code in the format of an Iranian national
// ID, with a deliberately WRONG check digit, so it can never be a real person's
// ID (SEC-F-012). It is derived from a hash. Nothing requires a valid check digit:
// the server only checks the pattern ^[A-Z0-9]{5,20}$, and the desktop app accepts
// codes without one.
func nationalCode(license, key string) string {
	sum := digest(license, "national-code", key)
	digits := make([]int, 9)
	var b strings.Builder
	for i := range digits {
		digits[i] = int(sum[i]) % 10
		b.WriteByte(byte('0' + digits[i]))
	}
	b.WriteByte(byte('0' + (iranianCheckDigit(digits)+1)%10))
	return b.String()
}

// iranianCheckDigit is the last digit of a valid Iranian national ID for its first nine.
func iranianCheckDigit(digits []int) int {
	sum := 0
	for i, d := range digits {
		sum += d * (10 - i)
	}
	remainder := sum % 11
	if remainder < 2 {
		return remainder
	}
	return 11 - remainder
}

// isValidNationalCode reports whether a code passes the Iranian national ID check.
func isValidNationalCode(code string) bool {
	if len(code) != 10 {
		return false
	}
	digits := make([]int, 9)
	for i := range digits {
		if code[i] < '0' || code[i] > '9' {
			return false
		}
		digits[i] = int(code[i] - '0')
	}
	return int(code[9]-'0') == iranianCheckDigit(digits)
}

// passportCode is an invented code in a clearly fake shape ("QATEST" and 8 digits),
// for a patient identified by another official code than a national ID (SEC-F-013).
func passportCode(license, key string) string {
	sum := digest(license, "passport-code", key)
	return fmt.Sprintf("%s%08d", fakePassportPrefix, binary.BigEndian.Uint32(sum[:4])%100_000_000)
}

// medicalCode is an invented medical council code in a clearly fake shape ("QA-" and
// 6 digits; SEC-F-013). Codes are unique among accounts on the server, so it is
// derived from the license too. For a demo license it is a plain 6-digit number
// without the prefix (SEC D4, demo-content.md section 3).
func medicalCode(license, key string) string {
	sum := digest(license, "medical-code", key)
	n := binary.BigEndian.Uint32(sum[:4])
	if isDemoLicense(license) {
		return fmt.Sprintf("%06d", demoMedicalCodeMin+n%(1_000_000-demoMedicalCodeMin))
	}
	return fmt.Sprintf("%s%06d", fakeMedicalCodePrefix, n%1_000_000)
}

// demoLicensePrefix marks a demo clinic's license (SEC D7: the hidden marker the
// demo records are found by). Only such a license gets plain medical codes and a
// dataset's computer name.
const demoLicensePrefix = "DEMO-"

// Demo medical codes have 6 digits with no leading zero.
const demoMedicalCodeMin = 100_000

func isDemoLicense(license string) bool {
	return strings.HasPrefix(strings.ToUpper(license), demoLicensePrefix)
}

// accountUsername is the login name of a seeded account, e.g. "qa-seed-001.dr1".
func accountUsername(license, key string) string {
	return strings.ToLower(strings.ReplaceAll(license, "/", "-")) + "." + key
}

// rngFor is a pseudo-random source that is the same on every run for the same
// clinic and scope, so dates, doctors and teeth do not change between runs.
func rngFor(license, scope string) *rand.Rand {
	sum := digest(license, "random", scope)
	return rand.New(rand.NewPCG(binary.BigEndian.Uint64(sum[:8]), binary.BigEndian.Uint64(sum[8:16])))
}
