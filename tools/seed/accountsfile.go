package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// The demo accounts file (D-051, SEC F1-F7): one line per demo account with its
// role, full name, username, password and desktop role, tab-separated, after a
// header line. Only this tool writes it; it never prints, logs or reports a
// password, and an error about the file names a line number, never its content.
const (
	demoPasswordLength = 12
	accountsFileFields = 5
	// Column of the username and of the password in a line.
	accountsFileUsername = 2
	accountsFilePassword = 3
	utf8BOM              = "\ufeff"
	// Windows line ends, so Notepad shows the file as written.
	lineEnd = "\r\n"
)

// accountsFile holds the demo accounts' passwords: read back from the file on a
// later run (F5), or generated per account (F1) and appended just before the
// account gets it.
type accountsFile struct {
	path   string
	header string
	ds     *dataset
	// Account key -> password, for the accounts in the file.
	passwords map[string]string
	// Accounts given a password by this run.
	issued map[string]bool
	// The file was created by this run.
	created bool
	// The folder's access rules were checked (F2).
	folderChecked bool
	// checkFolder checks the folder's access rules; a test may replace it.
	checkFolder func(dir string) error
}

// openAccountsFile reads the demo accounts file when it exists. It refuses a path
// inside a Git work tree, a file not in the expected form and an account the
// dataset does not have.
func openAccountsFile(path string, ds *dataset, usernameOf func(key string) string) (*accountsFile, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if repo := gitWorkTree(filepath.Dir(abs)); repo != "" {
		return nil, fmt.Errorf("-accounts-file %s is inside the Git repository %s: choose a folder outside every repository", abs, repo)
	}
	f := &accountsFile{
		path: abs, header: ds.AccountsFileHeader, ds: ds,
		passwords: map[string]string{}, issued: map[string]bool{}, checkFolder: checkPrivateFolder,
	}
	keyOf := map[string]string{}
	for _, a := range ds.Accounts {
		if a.SignUp {
			keyOf[strings.ToLower(usernameOf(a.Key))] = a.Key
		}
	}
	content, err := os.ReadFile(abs)
	if errors.Is(err, os.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return nil, fmt.Errorf("-accounts-file: %w", err)
	}
	if err := f.parse(content, keyOf); err != nil {
		return nil, fmt.Errorf("-accounts-file %s: %w", abs, err)
	}
	return f, nil
}

func (f *accountsFile) parse(content []byte, keyOf map[string]string) error {
	scanner := bufio.NewScanner(bytes.NewReader(bytes.TrimPrefix(content, []byte(utf8BOM))))
	line := 0
	for scanner.Scan() {
		line++
		text := strings.TrimRight(scanner.Text(), "\r")
		if line == 1 {
			if text != f.header {
				return errors.New("line 1 is not the header this tool writes")
			}
			continue
		}
		if strings.TrimSpace(text) == "" {
			continue
		}
		fields := strings.Split(text, "\t")
		if len(fields) != accountsFileFields {
			return fmt.Errorf("line %d is not in the form this tool writes", line)
		}
		key, ok := keyOf[strings.ToLower(fields[accountsFileUsername])]
		if !ok {
			return fmt.Errorf("line %d names an account the dataset does not have", line)
		}
		if _, twice := f.passwords[key]; twice {
			return fmt.Errorf("line %d names an account a second time", line)
		}
		if !strongEnough(fields[accountsFilePassword]) {
			return fmt.Errorf("line %d: the password breaks the server's rule", line)
		}
		f.passwords[key] = fields[accountsFilePassword]
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if line == 0 {
		return errors.New("the file is empty")
	}
	return nil
}

// exists reports whether the file existed when it was opened or was written since.
func (f *accountsFile) exists() bool {
	_, err := os.Stat(f.path)
	return err == nil
}

func (f *accountsFile) known(key string) string { return f.passwords[key] }

// issue generates the account's password and appends its line to the file (which
// it creates, never overwriting one, for the first account) before it is used.
func (f *accountsFile) issue(key string) (string, error) {
	if password := f.passwords[key]; password != "" {
		return password, nil
	}
	password, err := f.newPassword()
	if err != nil {
		return "", err
	}
	if err := f.ensureFolder(); err != nil {
		return "", err
	}
	var text strings.Builder
	flags := os.O_WRONLY | os.O_APPEND
	creating := !f.exists()
	if creating {
		flags = os.O_WRONLY | os.O_CREATE | os.O_EXCL
		text.WriteString(utf8BOM + f.header + lineEnd)
	}
	text.WriteString(f.line(key, password) + lineEnd)
	if err := writeFile(f.path, flags, text.String()); err != nil {
		return "", fmt.Errorf("write the accounts file: %w", err)
	}
	f.created = f.created || creating
	f.passwords[key] = password
	f.issued[key] = true
	return password, nil
}

// newPassword is a fresh 12-character password, different from every other in the file.
func (f *accountsFile) newPassword() (string, error) {
	for {
		password, err := generatePassword(demoPasswordLength)
		if err != nil {
			return "", err
		}
		unique := true
		for _, other := range f.passwords {
			unique = unique && other != password
		}
		if unique {
			return password, nil
		}
	}
}

func (f *accountsFile) line(key, password string) string {
	a := f.ds.account(key)
	fields := make([]string, accountsFileFields)
	fields[0], fields[1], fields[4] = a.RoleTitle, a.FullName, a.DesktopRole
	fields[accountsFileUsername] = a.Username
	fields[accountsFilePassword] = password
	return strings.Join(fields, "\t")
}

// withdraw removes the line of an account given a password by this run, and the
// whole file when this run created it and nothing else is left in it.
func (f *accountsFile) withdraw(key string) error {
	if !f.issued[key] {
		return nil
	}
	delete(f.passwords, key)
	delete(f.issued, key)
	if f.created && len(f.passwords) == 0 {
		f.created = false
		return os.Remove(f.path)
	}
	content, err := os.ReadFile(f.path)
	if err != nil {
		return err
	}
	username := strings.ToLower(f.ds.account(key).Username)
	var kept []string
	for i, text := range strings.SplitAfter(string(content), "\n") {
		fields := strings.Split(strings.TrimRight(text, "\r\n"), "\t")
		if i > 0 && len(fields) == accountsFileFields && strings.ToLower(fields[accountsFileUsername]) == username {
			continue
		}
		kept = append(kept, text)
	}
	return replaceFile(f.path, strings.Join(kept, ""))
}

func (f *accountsFile) strict() bool { return true }

func (f *accountsFile) file() string { return f.path }

func (f *accountsFile) reportLine() string {
	return fmt.Sprintf("The passwords of these accounts are in %s (they are not printed).", f.path)
}

// ensureFolder creates the file's folder and checks, once per run, that its access
// rules let nobody but the owner and the system in (SEC F2).
func (f *accountsFile) ensureFolder() error {
	if f.folderChecked {
		return nil
	}
	dir := filepath.Dir(f.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create the accounts folder: %w", err)
	}
	if err := f.checkFolder(dir); err != nil {
		return err
	}
	f.folderChecked = true
	return nil
}

func writeFile(path string, flags int, text string) error {
	file, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.WriteString(text); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

// replaceFile writes a new copy of the file next to it, then moves it over the old one.
func replaceFile(path, text string) error {
	suffix := make([]byte, 6)
	if _, err := rand.Read(suffix); err != nil {
		return err
	}
	temp := path + ".tmp-" + hex.EncodeToString(suffix)
	if err := writeFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, text); err != nil {
		return err
	}
	if err := os.Rename(temp, path); err != nil {
		_ = os.Remove(temp)
		return err
	}
	return nil
}

// Security identifiers that must not be allowed into the accounts file's folder
// (SEC F2): Everyone, Users, Authenticated Users, Guests, Anonymous.
var forbiddenSIDs = map[string]string{
	"S-1-1-0":      "Everyone",
	"S-1-5-32-545": "Users",
	"S-1-5-11":     "Authenticated Users",
	"S-1-5-32-546": "Guests",
	"S-1-5-7":      "Anonymous",
}

// aclScript prints the security identifier of every Allow rule of the folder in
// SEED_ACL_PATH (the path goes in the environment, never into the script text).
const aclScript = "$ErrorActionPreference = 'Stop'; " +
	"$acl = Get-Acl -LiteralPath $env:SEED_ACL_PATH; " +
	"foreach ($rule in $acl.GetAccessRules($true, $true, [System.Security.Principal.SecurityIdentifier])) " +
	"{ if ($rule.AccessControlType -eq 'Allow') { $rule.IdentityReference.Value } }"

// checkPrivateFolder reads the folder's access rules with Windows PowerShell (the
// same check as the DBA tools' Test-OwnerOnlyAcl) and refuses a folder any broad
// group may enter.
func checkPrivateFolder(dir string) error {
	if runtime.GOOS != "windows" {
		return errors.New("the accounts folder's access rules can only be checked on Windows")
	}
	powershell, err := windowsPowerShell()
	if err != nil {
		return err
	}
	cmd := exec.Command(powershell, "-NoProfile", "-NonInteractive", "-Command", aclScript)
	cmd.Env = append(os.Environ(), "SEED_ACL_PATH="+dir)
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("read the access rules of %s: %w", dir, err)
	}
	return checkSIDs(dir, string(out))
}

// windowsPowerShell is the full path of the system's Windows PowerShell, under
// %SystemRoot%, so no program of the same name found through PATH is run (SEC N-5).
func windowsPowerShell() (string, error) {
	root := os.Getenv("SystemRoot")
	if root == "" || !filepath.IsAbs(root) {
		return "", errors.New("SystemRoot is not set to an absolute path: cannot find Windows PowerShell")
	}
	path := filepath.Join(root, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	if _, err := os.Stat(path); err != nil {
		return "", fmt.Errorf("find Windows PowerShell: %w", err)
	}
	return path, nil
}

func checkSIDs(dir, output string) error {
	sids := strings.Fields(output)
	if len(sids) == 0 {
		return fmt.Errorf("no access rules could be read for %s", dir)
	}
	for _, sid := range sids {
		if name, forbidden := forbiddenSIDs[sid]; forbidden {
			return fmt.Errorf("%s lets %s in: use a folder only its owner can open (D:\\work\\dental\\.backups is one)", dir, name)
		}
	}
	return nil
}
