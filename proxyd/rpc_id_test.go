package proxyd

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsValidIDAllowList(t *testing.T) {
	tests := []struct {
		name  string
		id    string
		valid bool
	}{
		{"null", `null`, true},
		{"zero", `0`, true},
		{"one", `1`, true},
		{"max uint64", `18446744073709551615`, true},
		{"string", `"abc"`, true},
		{"numeric string", `"-2"`, true},
		{"non-ASCII string", "\"\u00e9\"", true},
		{"emoji string", "\"\U0001F680\"", true},
		{"line separator string", "\"\u2028\"", true},
		{"html string", `"<"`, true},
		{"very long string", `"` + strings.Repeat("a", 4096) + `"`, true},

		{"escaped quote", `"a\"b"`, true},
		{"escaped backslash", `"\\"`, true},
		{"escaped ascii", `"\u0061bc"`, true},
		{"escaped surrogate pair", `"\ud83d\ude80"`, true},
		{"escaped backslash then u", `"\\ud800"`, true},

		{"missing", ``, false},
		{"empty string", `""`, false},
		{"lone high surrogate", `"\ud800"`, false},
		{"lone low surrogate", `"\udc00"`, false},
		{"high surrogate then ascii", `"\ud800A"`, false},
		{"high surrogate then escaped ascii", `"\ud800\u0041"`, false},
		{"reversed surrogate pair", `"\ude80\ud83d"`, false},
		{"invalid escape", `"\x"`, false},
		{"invalid UTF-8", "\"\xff\xfe\"", false},
		{"truncated UTF-8", "\"\xc3\"", false},
		{"negative", `-2`, false},
		{"negative zero", `-0`, false},
		{"leading zero", `01`, false},
		{"plus sign", `+1`, false},
		{"fraction", `1.5`, false},
		{"integral fraction", `1.0`, false},
		{"exponent", `1e3`, false},
		{"upper exponent", `1E3`, false},
		{"above max uint64", `18446744073709551616`, false},
		{"huge integer", strings.Repeat("9", 100), false},
		{"true", `true`, false},
		{"false", `false`, false},
		{"object", `{"a":1}`, false},
		{"empty object", `{}`, false},
		{"array", `[1]`, false},
		{"empty array", `[]`, false},
		{"unterminated string", `"abc`, false},
		{"lone quote", `"`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.valid, IsValidID(json.RawMessage(tt.id)))
		})
	}
}

// TestValidateRPCReqIDAsParsed checks the id as it arrives from json.Unmarshal into RPCReq.
func TestValidateRPCReqIDAsParsed(t *testing.T) {
	tests := []struct {
		id    string
		valid bool
	}{
		{`null`, true},
		{` 7 `, true},
		{`"abc"`, true},
		{`-2`, false},
		{`true`, false},
		{`1.5`, false},
		{`1e3`, false},
		{`18446744073709551616`, false},
		{`{"a":1}`, false},
		{`[1]`, false},
	}
	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			req, err := ParseRPCReq([]byte(`{"jsonrpc":"2.0","method":"eth_chainId","id":` + tt.id + `}`))
			require.NoError(t, err)
			err = ValidateRPCReq(req)
			if tt.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				require.Contains(t, err.Error(), "invalid ID")
			}
		})
	}

	req, err := ParseRPCReq([]byte(`{"jsonrpc":"2.0","method":"eth_chainId"}`))
	require.NoError(t, err)
	require.Error(t, ValidateRPCReq(req))
}
