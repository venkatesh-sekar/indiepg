package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/venkatesh-sekar/indiepg/internal/auth"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbadmin"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
)

// maxPasswordInput is far more than two passwords need.
const maxPasswordInput = 4 << 10

// passwordKey is one password a command needs: its key in the JSON on standard
// input, and the login it is for.
type passwordKey struct{ key, login string }

// passwordSource is where a command gets its passwords from: standard input, or
// a credentials file it makes.
type passwordSource struct {
	cli         *dbCLI
	keys        []passwordKey
	database    string // empty when rotating: a login can belong to several
	defaultFile string
	replaces    bool          // the login exists and gets a new password
	login       dbmodel.Login // which login that is

	fromStdin, resume bool
	file              string

	given   map[string]dbmodel.Password
	started *atomic.Bool // set when the caller is about to change something
	used    string       // the credentials file obtain returned
	resumed bool         // it is from a run that did not finish
}

func (p *passwordSource) addFlags(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&p.fromStdin, "passwords-stdin", false, "read the passwords from standard input")
	cmd.Flags().StringVar(&p.file, "credentials-file", "", "save the generated passwords here (default a new file in /root)")
	cmd.MarkFlagsMutuallyExclusive("passwords-stdin", "credentials-file")
}

// read takes the passwords from standard input. It runs before anything is
// locked, so a slow writer or a person typing keeps nobody waiting.
func (p *passwordSource) read(ctx context.Context) error {
	if !p.fromStdin {
		return nil
	}
	var err error
	if isTerminal(p.cli.stdin) {
		p.given, err = p.prompt(ctx)
	} else {
		p.given, err = p.parse(ctx)
	}
	return err
}

func (p *passwordSource) parse(ctx context.Context) (map[string]dbmodel.Password, error) {
	raw, err := await(ctx, func() ([]byte, error) { return io.ReadAll(io.LimitReader(p.cli.stdin, maxPasswordInput+1)) })
	if err != nil {
		return nil, err
	}
	names := make([]string, len(p.keys))
	for i, k := range p.keys {
		names[i] = `"` + k.key + `"`
	}
	hint := "it must be one JSON object with exactly these keys: " + strings.Join(names, ", ")
	if len(raw) > maxPasswordInput {
		return nil, core.ValidationError("standard input is larger than 4 KiB").WithHint(hint)
	}
	// The decoder's own errors quote the input, so none of them is passed on.
	invalid := core.ValidationError("standard input is not the expected JSON object").WithHint(hint)
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, invalid
	}
	got := map[string]dbmodel.Password{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, invalid
		}
		key, _ := t.(string)
		if !slices.ContainsFunc(p.keys, func(k passwordKey) bool { return k.key == key }) {
			// Not named: with keys and values mixed up, it is a password.
			return nil, core.ValidationError("standard input has a key that is not expected").WithHint(hint)
		}
		if _, twice := got[key]; twice {
			return nil, core.ValidationError("standard input has the key %q twice", key).WithHint(hint)
		}
		if t, err = dec.Token(); err != nil {
			return nil, invalid
		}
		value, ok := t.(string)
		if !ok {
			return nil, core.ValidationError("the value of %q on standard input must be a string", key).WithHint(hint)
		}
		if err := checkPassword(key, value); err != nil {
			return nil, err
		}
		got[key] = dbmodel.Password(value)
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return nil, invalid
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, invalid
	}
	for _, k := range p.keys {
		if _, ok := got[k.key]; !ok {
			return nil, core.ValidationError("standard input lacks the key %q", k.key).WithHint(hint)
		}
	}
	return got, nil
}

func checkPassword(key, value string) error {
	err := core.ValidateNewPassword(value)
	if err == nil {
		return nil
	}
	return core.ValidationError("%q: %s", key, messageOf(err)).WithHint(hintOf(err))
}

// prompt asks for every password twice, with the terminal's echo off.
func (p *passwordSource) prompt(ctx context.Context) (map[string]dbmodel.Password, error) {
	saved, err := stty(p.cli.stdin, "-g")
	if err == nil {
		_, err = stty(p.cli.stdin, "-echo")
	}
	if err != nil {
		return nil, core.ValidationError("cannot turn off the echo of the terminal").
			WithHint("pipe the JSON object in, or leave out --passwords-stdin to have passwords generated")
	}
	defer func() { _, _ = stty(p.cli.stdin, saved) }()

	in := bufio.NewReader(p.cli.stdin)
	ask := func(what string) (string, error) {
		_, _ = fmt.Fprint(p.cli.stderr, what)
		line, err := await(ctx, func() (string, error) { return in.ReadString('\n') })
		_, _ = fmt.Fprintln(p.cli.stderr)
		if errors.Is(err, io.EOF) {
			err = core.ValidationError("no password was entered")
		}
		return strings.TrimRight(line, "\r\n"), err
	}
	got := map[string]dbmodel.Password{}
	for _, k := range p.keys {
		first, err := ask("New password for " + k.login + ": ")
		if err != nil {
			return nil, err
		}
		if err := checkPassword(k.key, first); err != nil {
			return nil, err
		}
		second, err := ask("Again: ")
		if err != nil {
			return nil, err
		}
		if first != second {
			return nil, core.ValidationError("the two passwords for %s differ", k.login)
		}
		got[k.key] = dbmodel.Password(first)
	}
	return got, nil
}

// await runs a blocking read and gives up on it when ctx ends.
func await[T any](ctx context.Context, read func() (T, error)) (T, error) {
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() {
		v, err := read()
		done <- result{v, err}
	}()
	select {
	case r := <-done:
		return r.value, r.err
	case <-ctx.Done():
		var none T
		return none, &core.Error{Code: core.CodeSafety, Message: "interrupted; nothing was changed"}
	}
}

func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	if err != nil || info.Mode()&fs.ModeCharDevice == 0 {
		return false
	}
	_, err = stty(f, "-g")
	return err == nil || errors.Is(err, exec.ErrNotFound)
}

// stty reads and sets terminal modes. It is part of coreutils; the alternative
// is one more Go module.
func stty(f *os.File, arg string) (string, error) {
	cmd := exec.Command("stty", arg)
	cmd.Stdin = f
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// single adapts obtain to the commands that need one password.
func (p *passwordSource) single(key string) func(context.Context, dbmodel.State) (dbadmin.Credential, error) {
	return func(_ context.Context, state dbmodel.State) (dbadmin.Credential, error) {
		got, file, err := p.obtain(state)
		cred := dbadmin.Credential{Password: got[key], File: file}
		if p.resumed {
			cred.Renew = func() (dbadmin.Credential, error) {
				got, err := p.renew(got, p.keys[0].login)
				return dbadmin.Credential{Password: got[key], File: file}, err
			}
		}
		return cred, err
	}
}

// app is single for the two logins of an app database.
func (p *passwordSource) app(_ context.Context, state dbmodel.State) (dbadmin.AppCredentials, error) {
	got, file, err := p.obtain(state)
	creds := func(got map[string]dbmodel.Password) dbadmin.AppCredentials {
		return dbadmin.AppCredentials{AppPasswords: dbmodel.AppPasswords{App: got["app"], Readonly: got["readonly"]}, File: file}
	}
	c := creds(got)
	if p.resumed {
		c.Renew = func(logins []string) (dbadmin.AppCredentials, error) {
			got, err := p.renew(got, logins...)
			return creds(got), err
		}
	}
	return c, err
}

// renew puts new passwords for logins in the credentials file obtain returned.
func (p *passwordSource) renew(got map[string]dbmodel.Password, logins ...string) (map[string]dbmodel.Password, error) {
	fresh := p.generate()
	for _, k := range p.keys {
		if !slices.Contains(logins, k.login) {
			fresh[k.key] = got[k.key]
		}
	}
	return fresh, replaceCredentials(p.used, p.contents(fresh))
}

// obtain returns the passwords by key, and the file they are saved in. The
// service calls it right before the first change.
func (p *passwordSource) obtain(state dbmodel.State) (map[string]dbmodel.Password, string, error) {
	got, file := p.given, ""
	if !p.fromStdin {
		var err error
		if got, file, err = p.fromFile(state); err != nil {
			return nil, "", err
		}
	}
	p.started.Store(true)
	p.used = file
	return got, file, nil
}

// finish marks the credentials file as belonging to logins that exist. A run
// that was interrupted leaves it unmarked, and the next one continues with it.
func (p *passwordSource) finish() error {
	if p.used == "" || p.replaces {
		return nil
	}
	c, err := readCredentials(p.used)
	if err != nil || c.Finished {
		return err
	}
	c.Finished = true
	return replaceCredentials(p.used, c)
}

func (p *passwordSource) fromFile(state dbmodel.State) (map[string]dbmodel.Password, string, error) {
	path, err := p.cli.credentialsPath(p.file, p.defaultFile)
	if err != nil {
		return nil, "", err
	}
	saved, err := readCredentials(path)
	switch {
	case errors.Is(err, fs.ErrNotExist) && p.resume:
		return nil, "", core.ValidationError("there is no credentials file %s to resume with", path).
			WithHint("give the file with --credentials-file, or leave out --resume to start a new rotation")
	case errors.Is(err, fs.ErrNotExist) && !p.replaces && state == dbmodel.StateReady:
		return nil, "", core.ConflictError("%s exists already, and there is no credentials file %s with its password", p.keys[0].login, path).
			WithHint("nothing was changed; give the present password with --passwords-stdin, or set a new one: indiepg db rotate-password " + p.keys[0].login)
	case errors.Is(err, fs.ErrNotExist):
		got := p.generate()
		return got, path, writeCredentials(path, p.contents(got))
	case err != nil:
		return nil, "", err
	case p.replaces && !p.resume:
		return nil, "", core.ConflictError("the credentials file %s exists already", path).
			WithHint("to finish a rotation that stopped, add --resume; for a new one, move the file away first or name another with --credentials-file")
	}
	if saved.Finished && !p.replaces && state != dbmodel.StateReady {
		// Whoever knew the passwords of the deleted login must not know the new ones.
		return nil, "", core.ConflictError("the credentials file %s is from an earlier %s", path, p.keys[0].login).
			WithHint("nothing was changed; move the file away or name another with --credentials-file to get new passwords")
	}
	got := map[string]dbmodel.Password{}
	for _, k := range p.keys {
		got[k.key] = dbmodel.Password(saved.Passwords[k.login])
		if core.ValidateNewPassword(saved.Passwords[k.login]) != nil {
			got = nil
			break
		}
	}
	if got == nil || !maps.Equal(p.contents(got).Passwords, saved.Passwords) || saved.Database != p.database {
		return nil, "", core.ConflictError("the credentials file %s exists already and is for something else", path).
			WithHint("nothing was changed; move the file away, or name another with --credentials-file")
	}
	if p.replaces && (p.login.ID == "" || saved.LoginID != p.login.ID) {
		return nil, "", core.ConflictError("the credentials file %s is not from a rotation of the present %s", path, p.keys[0].login).
			WithHint("nothing was changed; to start a new rotation, leave out --resume and name another file with --credentials-file")
	}
	if p.replaces && saved.Replaces != fingerprint(p.login) && !core.ScramMatches(p.login.Verifier.Reveal(), saved.Passwords[p.login.Name]) {
		return nil, "", core.ConflictError("the password of %s was changed again after the credentials file %s was written", p.login.Name, path).
			WithHint("nothing was changed, and the password in the file does not work; to start a new rotation, leave out --resume and name another file with --credentials-file")
	}
	// The file does not say whether its run was for this database or for an earlier
	// one of that name, whose passwords somebody may know. The service finds out
	// which logins have them, and has the others renewed.
	p.resumed = !p.replaces && state != dbmodel.StateReady
	return got, path, nil
}

func (p *passwordSource) generate() map[string]dbmodel.Password {
	got := map[string]dbmodel.Password{}
	for _, k := range p.keys {
		got[k.key] = dbmodel.Password(auth.GeneratePassword())
	}
	return got
}

// credentials is the content of a credentials file.
type credentials struct {
	Database  string            `json:"database,omitempty"`
	Passwords map[string]string `json:"passwords"` // by login
	// LoginID is set for a rotation. A later login of that name has another one.
	LoginID string `json:"login_id,omitempty"`
	// Replaces is the fingerprint of the password a rotation is to replace. Once
	// the login has neither that one nor the one in here, the file is outdated.
	Replaces string `json:"replaces,omitempty"`
	// Finished is set once the logins have these passwords. The file is then a
	// record, and not something to continue with for new logins.
	Finished bool `json:"finished,omitempty"`
}

// fingerprint tells one password of a login from the next without giving any of
// them away: every stored password has a salt of its own.
func fingerprint(l dbmodel.Login) string {
	sum := sha256.Sum256([]byte(l.Verifier.Reveal()))
	return hex.EncodeToString(sum[:])
}

func (p *passwordSource) contents(got map[string]dbmodel.Password) credentials {
	c := credentials{Database: p.database, LoginID: p.login.ID, Passwords: map[string]string{}}
	if p.replaces {
		c.Replaces = fingerprint(p.login)
	}
	for _, k := range p.keys {
		c.Passwords[k.login] = got[k.key].Reveal()
	}
	return c
}

// readCredentials reads a file an earlier run left. Anything a different user
// could have put there or read is refused.
func readCredentials(path string) (credentials, error) {
	var c credentials
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return c, fs.ErrNotExist
	}
	unusable := core.ConflictError("%s exists already and is not a credentials file only root can read", path).
		WithHint("nothing was changed; move it away, or name another file with --credentials-file")
	if err != nil {
		return c, unusable
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return c, unusable
	}
	if owner, ok := info.Sys().(*syscall.Stat_t); !ok || int(owner.Uid) != os.Geteuid() {
		return c, unusable
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxPasswordInput+1))
	if err != nil || len(raw) > maxPasswordInput || json.Unmarshal(raw, &c) != nil {
		return c, unusable
	}
	return c, nil
}

// replaceCredentials puts c in place of the credentials file at path, which the
// caller has read. The new content is complete before it gets that name, under a
// name that nobody else uses.
func replaceCredentials(path string, c credentials) error {
	removeCopies(path)
	var random [8]byte
	_, _ = rand.Read(random[:]) // never fails
	next := path + "." + hex.EncodeToString(random[:]) + ".tmp"
	if err := writeCredentials(next, c); err != nil {
		return err
	}
	err := os.Rename(next, path)
	if err == nil {
		return syncDir(filepath.Dir(path))
	}
	_ = os.Remove(next)
	return core.InternalError("replace the credentials file %s", path).Wrap(err).WithHint("nothing was changed")
}

// removeCopies removes what a crash in replaceCredentials left: a file with such a
// name that says nothing the credentials file does not say itself. All others stay.
func removeCopies(path string) {
	current, err := readCredentials(path)
	if err != nil {
		return
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	for _, e := range entries {
		middle, ours := strings.CutPrefix(e.Name(), filepath.Base(path)+".")
		middle, isCopy := strings.CutSuffix(middle, ".tmp")
		if raw, err := hex.DecodeString(middle); !ours || !isCopy || err != nil || len(raw) != 8 {
			continue
		}
		name := filepath.Join(filepath.Dir(path), e.Name())
		if c, err := readCredentials(name); err == nil && c.Database == current.Database && len(c.Passwords) > 0 && maps.Equal(c.Passwords, current.Passwords) {
			_ = os.Remove(name)
		}
	}
}

// writeCredentials makes a new file and does not return before it is on disk: a
// moment later Postgres has these passwords, and this is their only copy.
func writeCredentials(path string, c credentials) (err error) {
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return core.InternalError("encode the credentials").Wrap(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return core.ValidationError("cannot create the credentials file %s", path).Wrap(err).
			WithHint("nothing was changed; name a file in an existing directory with --credentials-file")
	}
	defer func() {
		if err != nil {
			_ = os.Remove(path)
			err = core.InternalError("save the credentials file %s", path).Wrap(err).WithHint("nothing was changed")
		}
	}()
	_, err = f.Write(append(raw, '\n'))
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
