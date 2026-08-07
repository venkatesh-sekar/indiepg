package pgbouncer

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/venkatesh-sekar/indiepg/internal/core"
)

func TestValidateListenAddressesOnHost(t *testing.T) {
	m := New(Options{})
	m.hostAddrs = func() ([]string, error) {
		return []string{"127.0.0.1", "10.1.0.5", "2001:db8::5"}, nil
	}
	for _, value := range []string{"127.0.0.1", "::1", "10.1.0.5", "10.1.0.5, 2001:db8::5", "*"} {
		require.NoError(t, m.validateListenAddressesOnHost(value), value)
	}
	err := m.validateListenAddressesOnHost("10.1.0.6")
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
	require.Contains(t, err.Error(), "not assigned to this server")
}

func TestNormalizeListenAddrCanonicalizesOrderAndRejectsNonUnicast(t *testing.T) {
	got, err := normalizeListenAddr("2001:db8::5, 10.1.0.5, ::ffff:10.1.0.5")
	require.NoError(t, err)
	require.Equal(t, "10.1.0.5,2001:db8::5", got)
	for _, value := range []string{"0.0.0.0", "::", "ff02::1", "fe80::1%eth0"} {
		_, err := normalizeListenAddr(value)
		require.Error(t, err, value)
	}
}
