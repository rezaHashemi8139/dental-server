package main

import (
	"bufio"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	generatedPasswordLength = 24
	passwordAlphabet        = "abcdefghijkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	minPasswordLength       = 8
)

// credentials hold the passwords of the seeded accounts. No implementation ever
// prints or logs a password, or puts one in an error message.
type credentials interface {
	// known is the account's password when this run knows it.
	known(key string) string
	// issue gives the account a password for its sign-up, saved before it is used.
	issue(key string) (string, error)
	// withdraw forgets the password issue gave the account in this run, when the
	// server refused the account.
	withdraw(key string) error
	// strict: stop on any account conflict instead of noting it (demo, SEC N-3).
	strict() bool
	// file is where the passwords are written, or "".
	file() string
	// reportLine says where the passwords are, never what they are.
	reportLine() string
}

// testPassword is the password of every seeded account that can log in (the QA
// dataset). It is never printed or logged; a generated one is written to a file
// outside any Git repository, so it cannot be committed by accident.
type testPassword struct {
	value string
	// Where a generated password is written; empty when it was read from a file.
	path    string
	written bool
}

// preparePassword reads the password from passwordFile (a later run, to reuse the
// accounts of an earlier one) or generates a new one, to be written in passwordDir
// by save() just before the first account gets it.
func preparePassword(passwordFile, passwordDir, license string, now time.Time) (*testPassword, error) {
	if passwordFile != "" {
		value, err := readPassword(passwordFile)
		if err != nil {
			return nil, err
		}
		return &testPassword{value: value}, nil
	}
	if passwordDir == "" {
		return nil, errors.New("give -password-dir (a folder outside any Git repository, for the generated password) " +
			"or -password-file (the file an earlier run wrote)")
	}
	dir, err := filepath.Abs(passwordDir)
	if err != nil {
		return nil, err
	}
	if repo := gitWorkTree(dir); repo != "" {
		return nil, fmt.Errorf("-password-dir %s is inside the Git repository %s: choose a folder outside every repository", dir, repo)
	}
	value, err := generatePassword(generatedPasswordLength)
	if err != nil {
		return nil, err
	}
	name := fmt.Sprintf("%s-%s.password", accountUsername(license, "seed"), now.Format("20060102-150405"))
	return &testPassword{value: value, path: filepath.Join(dir, name)}, nil
}

// The one password is every account's.
func (p *testPassword) known(string) string { return p.value }

func (p *testPassword) issue(string) (string, error) {
	if err := p.save(); err != nil {
		return "", err
	}
	return p.value, nil
}

// withdraw removes the password file when the owner was refused: no account has
// the password then (later accounts are only noted, never withdrawn).
func (p *testPassword) withdraw(key string) error {
	if key != ownerKey {
		return nil
	}
	return p.discard()
}

func (p *testPassword) strict() bool { return false }

func (p *testPassword) file() string { return p.path }

func (p *testPassword) reportLine() string {
	if p.path != "" && p.written {
		return fmt.Sprintf("The test password of these accounts was written to %s (it is not printed).", p.path)
	}
	return "The accounts use the password from -password-file."
}

// save writes a generated password to its file, once, never overwriting a file.
func (p *testPassword) save() error {
	if p.path == "" || p.written {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p.path), 0o700); err != nil {
		return fmt.Errorf("create the password folder: %w", err)
	}
	file, err := os.OpenFile(p.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("write the password file: %w", err)
	}
	if _, err := file.WriteString(p.value + "\n"); err != nil {
		_ = file.Close()
		return fmt.Errorf("write the password file: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("write the password file: %w", err)
	}
	p.written = true
	return nil
}

// discard removes a password file written by this run when no account got the password.
func (p *testPassword) discard() error {
	if !p.written {
		return nil
	}
	p.written = false
	return os.Remove(p.path)
}

func readPassword(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("-password-file: %w", err)
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return "", fmt.Errorf("-password-file: %w", err)
		}
		return "", errors.New("-password-file is empty")
	}
	value := strings.TrimSpace(scanner.Text())
	if !strongEnough(value) {
		return "", errors.New("-password-file: the password must have at least 8 characters, a lowercase letter, " +
			"an uppercase letter and a digit (the server's rule)")
	}
	return value, nil
}

func generatePassword(length int) (string, error) {
	for {
		b := make([]byte, length)
		if _, err := rand.Read(b); err != nil {
			return "", fmt.Errorf("generate a password: %w", err)
		}
		for i := range b {
			// 256 is not a multiple of the alphabet's size: a slight bias, harmless here.
			b[i] = passwordAlphabet[int(b[i])%len(passwordAlphabet)]
		}
		if value := string(b); strongEnough(value) {
			return value, nil
		}
	}
}

// strongEnough is the server's password rule (SignUpRequest.password).
func strongEnough(value string) bool {
	var lower, upper, digit bool
	for _, r := range value {
		lower = lower || ('a' <= r && r <= 'z')
		upper = upper || ('A' <= r && r <= 'Z')
		digit = digit || ('0' <= r && r <= '9')
	}
	return len(value) >= minPasswordLength && lower && upper && digit
}

// gitWorkTree is the folder of the Git work tree dir is in (it or a parent holds
// .git), or "" when there is none.
func gitWorkTree(dir string) string {
	for current := dir; ; {
		if _, err := os.Stat(filepath.Join(current, ".git")); err == nil {
			return current
		}
		parent := filepath.Dir(current)
		if parent == current {
			return ""
		}
		current = parent
	}
}
