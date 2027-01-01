package core

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"strconv"
	"strings"
)

// SCRAM-SHA-256 parameters PostgreSQL itself uses by default (RFC 7677).
const (
	scramPrefix     = "SCRAM-SHA-256$"
	scramIterations = 4096
	scramSaltLen    = 16
	// scramMaxIterations bounds the work ScramMatches does for a stored verifier.
	// scram_iterations is an operator setting on PostgreSQL 16+; anything above
	// this is treated as "does not match" instead of blocking for minutes.
	scramMaxIterations = 10_000_000
)

// ScramVerifier returns the SCRAM-SHA-256 verifier PostgreSQL would store for
// password. Sending it in place of the plaintext in CREATE/ALTER ROLE ...
// PASSWORD keeps the plaintext out of the server log and pg_stat_statements,
// both of which record the statement text.
//
// Only printable ASCII is accepted. Clients normalize a password with SASLprep
// before they log in, which leaves printable ASCII alone; for anything else a
// verifier computed here could reject the right password.
func ScramVerifier(password string) (string, error) {
	if password == "" {
		return "", ValidationError("password cannot be empty")
	}
	for i := 0; i < len(password); i++ {
		if password[i] < 0x20 || password[i] > 0x7e {
			return "", ValidationError("password may contain only printable ASCII characters")
		}
	}
	salt := make([]byte, scramSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", InternalError("generating a password salt").Wrap(err)
	}
	stored, server, err := scramKeys(password, salt, scramIterations)
	if err != nil {
		return "", InternalError("deriving the password verifier").Wrap(err)
	}
	b64 := base64.StdEncoding.EncodeToString
	return scramPrefix + strconv.Itoa(scramIterations) + ":" + b64(salt) + "$" + b64(stored) + ":" + b64(server), nil
}

// ScramMatches reports whether password is the one verifier was made from. It
// is false for an empty, md5 or malformed verifier. The comparison takes
// constant time.
func ScramMatches(verifier, password string) bool {
	rest, ok := strings.CutPrefix(verifier, scramPrefix)
	if !ok {
		return false
	}
	params, keys, ok := strings.Cut(rest, "$")
	if !ok {
		return false
	}
	iterText, saltText, ok := strings.Cut(params, ":")
	if !ok {
		return false
	}
	storedText, serverText, ok := strings.Cut(keys, ":")
	if !ok {
		return false
	}
	iterations, err := strconv.Atoi(iterText)
	if err != nil || iterations < 1 || iterations > scramMaxIterations {
		return false
	}
	salt, err1 := base64.StdEncoding.DecodeString(saltText)
	wantStored, err2 := base64.StdEncoding.DecodeString(storedText)
	wantServer, err3 := base64.StdEncoding.DecodeString(serverText)
	if err1 != nil || err2 != nil || err3 != nil {
		return false
	}
	stored, server, err := scramKeys(password, salt, iterations)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(stored, wantStored)&subtle.ConstantTimeCompare(server, wantServer) == 1
}

// scramKeys derives the StoredKey and ServerKey of RFC 5802.
func scramKeys(password string, salt []byte, iterations int) (stored, server []byte, err error) {
	salted, err := pbkdf2.Key(sha256.New, password, salt, iterations, sha256.Size)
	if err != nil {
		return nil, nil, err
	}
	mac := func(message string) []byte {
		h := hmac.New(sha256.New, salted)
		h.Write([]byte(message))
		return h.Sum(nil)
	}
	storedKey := sha256.Sum256(mac("Client Key"))
	return storedKey[:], mac("Server Key"), nil
}

// Limits of a password handed to the panel from outside.
const (
	newPasswordMin = 24
	newPasswordMax = 128
)

// ValidateNewPassword checks a password that was supplied rather than generated:
// 24 to 128 characters out of A-Z a-z 0-9 . _ ~ -. Those need no escaping in a
// connection URL and no SASLprep. The error never contains the value.
func ValidateNewPassword(password string) error {
	hint := "use " + strconv.Itoa(newPasswordMin) + " to " + strconv.Itoa(newPasswordMax) +
		" characters out of A-Z a-z 0-9 . _ ~ -"
	if len(password) < newPasswordMin || len(password) > newPasswordMax {
		return ValidationError("password has the wrong length").WithHint(hint)
	}
	for i := 0; i < len(password); i++ {
		c := password[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9',
			c == '.', c == '_', c == '~', c == '-':
		default:
			return ValidationError("password contains a character that is not allowed").WithHint(hint)
		}
	}
	return nil
}
