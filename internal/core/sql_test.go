package core

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateIdentifier(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{"simple", "users", false},
		{"underscore start", "_internal", false},
		{"with digits", "app_v2", false},
		{"mixed case", "MyTable", false},
		{"max length", "a123456789012345678901234567890123456789012345678901234567890123", true},
		{"sixty three ok", "a12345678901234567890123456789012345678901234567890123456789012", false},
		{"empty", "", true},
		{"leading digit", "2cool", true},
		{"hyphen", "my-table", true},
		{"space", "my table", true},
		{"quote injection", `a"; DROP TABLE x; --`, true},
		{"reserved select", "select", true},
		{"reserved upper", "TABLE", true},
		{"reserved user", "user", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateIdentifier(tc.input, "table")
			if tc.wantErr {
				require.Error(t, err)
				require.Equal(t, CodeValidation, CodeOf(err))
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestValidateCatalogName(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		// Names that exist in real databases and MUST be browsable even though
		// ValidateIdentifier refuses them.
		{"public schema", "public", false},
		{"prisma User table", "User", false},
		{"reserved word user", "user", false},
		{"hyphenated", "my-app", false},
		{"with space", "My Table", false},
		{"mixed case", "OrderItems", false},
		{"unicode", "café", false},
		{"quote char is inert (bound/quoted downstream)", `a"b`, false},
		{"sixty three ok", "a12345678901234567890123456789012345678901234567890123456789012", false},
		// The only true impossibilities.
		{"empty", "", true},
		{"over max length", "a123456789012345678901234567890123456789012345678901234567890123", true},
		{"newline", "a\nb", true},
		{"nul", "a\x00b", true},
		{"escape char", "a\x1bb", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateCatalogName(tc.input, "table")
			if tc.wantErr {
				require.Error(t, err)
				require.Equal(t, CodeValidation, CodeOf(err))
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestQuoteIdent(t *testing.T) {
	require.Equal(t, `"users"`, QuoteIdent("users"))
	require.Equal(t, `"My Table"`, QuoteIdent("My Table"))
	require.Equal(t, `"a""b"`, QuoteIdent(`a"b`))
	// Injection attempt becomes an inert quoted string.
	require.Equal(t, `"x""; DROP TABLE y; --"`, QuoteIdent(`x"; DROP TABLE y; --`))
}

func TestQuoteQualified(t *testing.T) {
	require.Equal(t, `"public"."users"`, QuoteQualified("public", "users"))
	require.Equal(t, `"users"`, QuoteQualified("", "users"))
}

func TestQuoteLiteral(t *testing.T) {
	require.Equal(t, `'hello'`, QuoteLiteral("hello"))
	require.Equal(t, `'O''Brien'`, QuoteLiteral("O'Brien"))
	require.Equal(t, `E'a\\b'`, QuoteLiteral(`a\b`))
	require.Equal(t, `E'a\\b''c'`, QuoteLiteral(`a\b'c`))
}

func TestLibpqDBName(t *testing.T) {
	require.Equal(t, "appdb", LibpqDBName("appdb"))
	require.Equal(t, "my-app", LibpqDBName("my-app"))
	require.Equal(t, "dbname='a=b'", LibpqDBName("a=b"))
	require.Equal(t, `dbname='it\'s=\\x'`, LibpqDBName(`it's=\x`))
	require.Equal(t, "dbname='postgres://h/db'", LibpqDBName("postgres://h/db"))
}
