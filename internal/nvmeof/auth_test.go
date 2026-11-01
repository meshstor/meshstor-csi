// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nvmeof_test

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meshstor/meshstor-csi/internal/nvmeof"
)

// encodeAuthenticationKey builds a key in the kernel text format around an
// arbitrary secret, so tests can produce every length the format allows.
func encodeAuthenticationKey(secret []byte) string {
	blob := binary.LittleEndian.AppendUint32(bytes.Clone(secret), crc32.ChecksumIEEE(secret))

	return "DHHC-1:00:" + base64.StdEncoding.EncodeToString(blob) + ":"
}

// authenticationKeyBody returns the base64 body between the prefix and the
// trailing colon, which no error or redacted text may ever contain.
func authenticationKeyBody(key string) string {
	return strings.TrimSuffix(strings.TrimPrefix(key, "DHHC-1:00:"), ":")
}

func generateAuthenticationKey(t *testing.T) string {
	t.Helper()

	key, err := nvmeof.GenerateAuthenticationKey()
	require.NoError(t, err)

	return key
}

func TestGenerateAuthenticationKey_RoundTrips(t *testing.T) {
	t.Parallel()

	key, err := nvmeof.GenerateAuthenticationKey()
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(key, "DHHC-1:00:"), "key must carry the kernel prefix")
	assert.True(t, strings.HasSuffix(key, ":"), "key must end with a colon")
	require.NoError(t, nvmeof.ValidateAuthenticationKey(key))

	decoded, err := base64.StdEncoding.DecodeString(authenticationKeyBody(key))
	require.NoError(t, err)
	assert.Len(t, decoded, 36, "32-byte key plus 4-byte CRC-32")

	other, err := nvmeof.GenerateAuthenticationKey()
	require.NoError(t, err)
	assert.NotEqual(t, key, other)
}

func TestValidateAuthenticationKey_AcceptsKernelKeyLengths(t *testing.T) {
	t.Parallel()

	for _, length := range []int{32, 48, 64} {
		key := encodeAuthenticationKey(bytes.Repeat([]byte{0x5a}, length))
		require.NoError(t, nvmeof.ValidateAuthenticationKey(key), "key length %d", length)
	}
}

func TestValidateAuthenticationKey_RejectsMalformed(t *testing.T) {
	t.Parallel()

	validKey := generateAuthenticationKey(t)
	body := authenticationKeyBody(validKey)

	decoded, err := base64.StdEncoding.DecodeString(body)
	require.NoError(t, err)
	decoded[len(decoded)-1] ^= 0xff
	flippedBody := base64.StdEncoding.EncodeToString(decoded)

	shortKey := encodeAuthenticationKey(bytes.Repeat([]byte{0x5a}, 31))
	shortBody := authenticationKeyBody(shortKey)

	tests := []struct {
		name string
		key  string
		body string
		rule string
	}{
		{name: "one_digit_hash_field", key: "DHHC-1:0:" + body + ":", body: body, rule: "must start with"},
		{name: "wrong_hash_field", key: "DHHC-1:01:" + body + ":", body: body, rule: "must start with"},
		{name: "missing_trailing_colon", key: "DHHC-1:00:" + body, body: body, rule: "must end with"},
		{name: "flipped_crc_byte", key: "DHHC-1:00:" + flippedBody + ":", body: flippedBody, rule: "CRC-32"},
		{name: "decoded_length_35", key: shortKey, body: shortBody, rule: "36, 52 or 68 bytes"},
		{name: "embedded_newline", key: "DHHC-1:00:" + body[:20] + "\n" + body[20:] + ":", body: body[20:], rule: "base64"},
		{name: "not_base64", key: "DHHC-1:00:" + strings.ReplaceAll(body, "A", "*") + "*:", body: body, rule: "base64"},
		{name: "empty", key: "", body: body, rule: "empty"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := nvmeof.ValidateAuthenticationKey(tt.key)
			require.ErrorIs(t, err, nvmeof.ErrMalformedAuthenticationKey)
			assert.Contains(t, err.Error(), tt.rule, "error text names the failed rule")
			assert.NotContains(t, err.Error(), tt.body, "error text must never carry key material")
		})
	}
}

func TestParseAuthenticationKeys_TrimsWhitespace(t *testing.T) {
	t.Parallel()

	hostKey := generateAuthenticationKey(t)
	controllerKey := generateAuthenticationKey(t)

	keys, err := nvmeof.ParseAuthenticationKeys(map[string][]byte{
		"hostKey": []byte(" " + hostKey + "\n"),
		"ctrlKey": []byte(controllerKey + "\n"),
	})
	require.NoError(t, err)
	assert.Equal(t, hostKey, keys.HostKey)
	assert.Equal(t, controllerKey, keys.ControllerKey)
}

func TestParseAuthenticationKeys_RejectsMissingField(t *testing.T) {
	t.Parallel()

	hostKey := generateAuthenticationKey(t)
	controllerKey := generateAuthenticationKey(t)

	tests := []struct {
		name         string
		data         map[string][]byte
		missingField string
		presentKey   string
	}{
		{name: "missing_ctrlKey", data: map[string][]byte{"hostKey": []byte(hostKey)}, missingField: "ctrlKey", presentKey: hostKey},
		{name: "missing_hostKey", data: map[string][]byte{"ctrlKey": []byte(controllerKey)}, missingField: "hostKey", presentKey: controllerKey},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			keys, err := nvmeof.ParseAuthenticationKeys(tt.data)
			require.ErrorIs(t, err, nvmeof.ErrMalformedAuthenticationKey)
			assert.Contains(t, err.Error(), tt.missingField)
			assert.NotContains(t, err.Error(), tt.presentKey)
			assert.Equal(t, nvmeof.AuthenticationKeys{}, keys)
		})
	}
}

func TestRedactAuthenticationKeys_StripsEveryForm(t *testing.T) {
	t.Parallel()

	hostKey := generateAuthenticationKey(t)
	controllerKey := generateAuthenticationKey(t)

	text := "Failed to parse ctrl info for \"nqn=x,dhchap_secret=" + hostKey + ",dhchap_ctrl_secret=" + controllerKey + ",hostnqn=y\" and again " + hostKey
	out := nvmeof.RedactAuthenticationKeys(text, nvmeof.AuthenticationKeys{HostKey: hostKey, ControllerKey: controllerKey})

	assert.NotContains(t, out, hostKey)
	assert.NotContains(t, out, controllerKey)
	assert.Contains(t, out, "dhchap_secret=<redacted>,dhchap_ctrl_secret=<redacted>,hostnqn=y")
	assert.Contains(t, out, "and again <redacted>")
}

func TestRedactAuthenticationKeys_WithoutKeysRewritesOptionsOnly(t *testing.T) {
	t.Parallel()

	text := "nqn=x,dhchap_secret=unknown dhchap_ctrl_secret=other\nnext line"
	out := nvmeof.RedactAuthenticationKeys(text, nvmeof.AuthenticationKeys{})

	assert.Equal(t, "nqn=x,dhchap_secret=<redacted> dhchap_ctrl_secret=<redacted>\nnext line", out)
}
