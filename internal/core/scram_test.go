package core

import (
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The example exchange of RFC 7677 section 3 (user "user", password "pencil"):
// its salt and iteration count, with the keys those give.
const rfc7677Verifier = "SCRAM-SHA-256$4096:W22ZaJ0SNY7soEsUEjb6gQ==$" +
	"WG5d8oPm3OtcPnkdi4Uo7BkeZkBFzpcXkuLmtbsT4qY=:wfPLwcE6nTWhTAmQ7tl2KeoiWGPlZqQxSrmfPwDl2dU="

func TestScramMatches(t *testing.T) {
	require.True(t, ScramMatches(rfc7677Verifier, "pencil"))
	for name, tc := range map[string]struct{ verifier, password string }{
		"wrong password":      {rfc7677Verifier, "pencil2"},
		"empty password":      {rfc7677Verifier, ""},
		"no stored password":  {"", ""},
		"md5":                 {"md5a3556571e93b0d20722ba62be61e8c2d", "pencil"},
		"plaintext":           {"pencil", "pencil"},
		"cut off":             {rfc7677Verifier[:60], "pencil"},
		"zero iterations":     {strings.Replace(rfc7677Verifier, "4096", "0", 1), "pencil"},
		"too many iterations": {strings.Replace(rfc7677Verifier, "4096", "2000000000", 1), "pencil"},
		"empty keys":          {"SCRAM-SHA-256$4096:W22ZaJ0SNY7soEsUEjb6gQ==$:", "pencil"},
		"other server key":    {rfc7677Verifier[:len(rfc7677Verifier)-4] + "AAA=", "pencil"},
	} {
		require.False(t, ScramMatches(tc.verifier, tc.password), name)
	}
}

func TestScramVerifier(t *testing.T) {
	const pw = "a-Password_with.24~chars"
	v, err := ScramVerifier(pw)
	require.NoError(t, err)
	require.Regexp(t, regexp.MustCompile(`^SCRAM-SHA-256\$4096:[A-Za-z0-9+/]{22}==\$[A-Za-z0-9+/]{43}=:[A-Za-z0-9+/]{43}=$`), v)
	require.NotContains(t, v, pw)
	require.True(t, ScramMatches(v, pw))
	require.False(t, ScramMatches(v, pw+"x"))

	again, err := ScramVerifier(pw)
	require.NoError(t, err)
	require.NotEqual(t, v, again, "every verifier has its own salt")
}

func TestScramVerifier_refusesWhatItCannotHashSafely(t *testing.T) {
	for _, pw := range []string{"", "pässword-with-an-umlaut", "tab\tinside", "nul\x00inside", "del\x7f"} {
		_, err := ScramVerifier(pw)
		require.Error(t, err)
		require.Equal(t, CodeValidation, CodeOf(err))
		if pw != "" {
			require.NotContains(t, err.Error(), pw)
		}
	}
}

func TestValidateNewPassword(t *testing.T) {
	ok := strings.Repeat("aZ9._~-x", 3)
	require.Len(t, ok, 24)
	require.NoError(t, ValidateNewPassword(ok))
	require.NoError(t, ValidateNewPassword(strings.Repeat("a", 128)))

	for _, bad := range []string{
		"", ok[:23], strings.Repeat("a", 129), ok + " ", ok + "/", ok + "'", ok + "\n", ok + "é", ok + "%41",
	} {
		err := ValidateNewPassword(bad)
		require.Error(t, err, "%d characters", len(bad))
		require.Equal(t, CodeValidation, CodeOf(err))
		if bad != "" {
			var typed *Error
			require.True(t, errors.As(err, &typed))
			require.NotContains(t, typed.Message+typed.Hint, bad)
		}
	}
}
