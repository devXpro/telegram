package testlog_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/internal/testlog"
)

func TestHasNumber(t *testing.T) {
	for _, c := range []struct {
		s, n string
		want bool
	}{
		{`{"code":"35187"}`, "35187", true},
		{`code=35187`, "35187", true},
		{`35187`, "35187", true},
		{`PhoneCode: 35187, PhoneCodeHash`, "35187", true},
		{`{"duration":1.625351875}`, "35187", false},
		{`{"id":135187}`, "35187", false},
		{`351870`, "35187", false},
		{`call +99966 2 0001 now`, "99966 2 0001", true},
		{`{"phone":"+9996620001"}`, "9996620001", true},
		{`{"phone":"+9996620001"}`, "20001", false}, // why every form is checked
		{`{"salt":99966200017}`, "9996620001", false},
	} {
		require.Equal(t, c.want, testlog.HasNumber(c.s, c.n), "%s in %s", c.n, c.s)
	}
}
