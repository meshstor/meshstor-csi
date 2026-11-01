// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nvmeof

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"regexp"
	"strings"
)

const (
	// AuthenticationHash is the DH-HMAC-CHAP hash every target host entry requires.
	AuthenticationHash = "hmac(sha256)"

	// AuthenticationDiffieHellmanGroup is the DH group every target host entry
	// requires; the ephemeral exchange makes each authentication transcript
	// unique, which resists replay analysis.
	AuthenticationDiffieHellmanGroup = "ffdhe3072"

	// AuthenticationKeyPrefix opens every key in the kernel text format; the
	// "00" hash field means the secret is used as is, without a transform.
	AuthenticationKeyPrefix = "DHHC-1:00:"

	// AuthenticationKeyLength is the byte length of a generated secret.
	AuthenticationKeyLength = 32

	// SecretFieldHostKey is the Secret data field holding the key every host
	// proves itself with.
	SecretFieldHostKey = "hostKey"

	// SecretFieldControllerKey is the Secret data field holding the key every
	// target controller proves itself with.
	SecretFieldControllerKey = "ctrlKey"

	// RotatedAtAnnotation records on the Secret when its keys were generated.
	RotatedAtAnnotation = "meshstor.io/rotated-at"

	// authenticationKeyChecksumLength is the CRC-32 trailer the kernel expects
	// after the secret inside the base64 body.
	authenticationKeyChecksumLength = 4

	// redactedValue replaces key material in text bound for logs and errors.
	redactedValue = "<redacted>"
)

var (
	// ErrMalformedAuthenticationKey indicates a key outside the format this
	// driver accepts.
	ErrMalformedAuthenticationKey = errors.New("malformed DH-HMAC-CHAP key")

	// ErrAuthenticationKeysRequired indicates an export or connect attempted
	// without keys, which would leave the subsystem open to any host.
	ErrAuthenticationKeysRequired = errors.New("NVMe-oF authentication keys are required")
)

// hostSecretOptionPattern and controllerSecretOptionPattern match the secrets
// inside a kernel option string as libnvme prints it on a failed connect.
//
//nolint:gochecknoglobals // compiled once
var (
	hostSecretOptionPattern       = regexp.MustCompile(`dhchap_secret=[^,\s]*`)
	controllerSecretOptionPattern = regexp.MustCompile(`dhchap_ctrl_secret=[^,\s]*`)
)

// AuthenticationKeys is the cluster key pair in kernel text format; the zero
// value means "unavailable" at the tick level.
type AuthenticationKeys struct {
	HostKey       string
	ControllerKey string
}

// GenerateAuthenticationKey returns a fresh random key in the kernel text
// format "DHHC-1:00:<base64 of secret || crc32le(secret)>:".
func GenerateAuthenticationKey() (string, error) {
	secret := make([]byte, AuthenticationKeyLength, AuthenticationKeyLength+authenticationKeyChecksumLength)

	_, err := rand.Read(secret)
	if err != nil {
		return "", fmt.Errorf("failed to read random bytes for a DH-HMAC-CHAP key: %w", err)
	}

	blob := binary.LittleEndian.AppendUint32(secret, crc32.ChecksumIEEE(secret))

	return AuthenticationKeyPrefix + base64.StdEncoding.EncodeToString(blob) + ":", nil
}

// ValidateAuthenticationKey checks a key against the format this driver
// accepts, so a bad admin-supplied key is refused before it reaches configfs
// or nvme-cli. Its prefix and colon rules are stricter than the kernel's,
// which also takes the hash ids 01-03 (a transformed secret) and a key without
// the trailing colon. The error names the failed rule, never the key.
func ValidateAuthenticationKey(key string) error {
	if key == "" {
		return fmt.Errorf("%w: empty", ErrMalformedAuthenticationKey)
	}

	if !strings.HasPrefix(key, AuthenticationKeyPrefix) {
		return fmt.Errorf("%w: must start with %q", ErrMalformedAuthenticationKey, AuthenticationKeyPrefix)
	}

	if !strings.HasSuffix(key, ":") {
		return fmt.Errorf("%w: must end with %q", ErrMalformedAuthenticationKey, ":")
	}

	body := strings.TrimSuffix(strings.TrimPrefix(key, AuthenticationKeyPrefix), ":")

	// Re-encoding catches what the Go decoder tolerates but the kernel does not:
	// embedded line breaks and non-zero padding bits.
	decoded, err := base64.StdEncoding.DecodeString(body)
	if err != nil || base64.StdEncoding.EncodeToString(decoded) != body {
		return fmt.Errorf("%w: body must be padded standard base64", ErrMalformedAuthenticationKey)
	}

	// The kernel accepts a 32-, 48- or 64-byte secret, each followed by its CRC-32.
	switch len(decoded) {
	case 36, 52, 68: //nolint:mnd // the kernel's secret lengths plus the CRC-32 trailer
	default:
		return fmt.Errorf("%w: decoded body must be 36, 52 or 68 bytes long", ErrMalformedAuthenticationKey)
	}

	secret := decoded[:len(decoded)-authenticationKeyChecksumLength]
	checksum := decoded[len(decoded)-authenticationKeyChecksumLength:]
	if binary.LittleEndian.Uint32(checksum) != crc32.ChecksumIEEE(secret) {
		return fmt.Errorf("%w: CRC-32 trailer does not match the secret", ErrMalformedAuthenticationKey)
	}

	return nil
}

// ParseAuthenticationKeys reads and validates both keys from the data of the
// authentication Secret. Whitespace around a value is trimmed, since admins
// commonly create the Secret from files ending in a newline.
func ParseAuthenticationKeys(data map[string][]byte) (AuthenticationKeys, error) {
	hostKey := strings.TrimSpace(string(data[SecretFieldHostKey]))

	err := ValidateAuthenticationKey(hostKey)
	if err != nil {
		return AuthenticationKeys{}, fmt.Errorf("secret field %s: %w", SecretFieldHostKey, err)
	}

	controllerKey := strings.TrimSpace(string(data[SecretFieldControllerKey]))

	err = ValidateAuthenticationKey(controllerKey)
	if err != nil {
		return AuthenticationKeys{}, fmt.Errorf("secret field %s: %w", SecretFieldControllerKey, err)
	}

	return AuthenticationKeys{HostKey: hostKey, ControllerKey: controllerKey}, nil
}

// RedactAuthenticationKeys strips key material from text bound for a log line
// or an error: libnvme prints the full kernel option string, both secrets
// included, at error level when a connect fails.
func RedactAuthenticationKeys(text string, keys AuthenticationKeys) string {
	// An empty old string would make strings.ReplaceAll insert the
	// replacement between every rune.
	if keys.HostKey != "" {
		text = strings.ReplaceAll(text, keys.HostKey, redactedValue)
	}

	if keys.ControllerKey != "" {
		text = strings.ReplaceAll(text, keys.ControllerKey, redactedValue)
	}

	text = hostSecretOptionPattern.ReplaceAllLiteralString(text, "dhchap_secret="+redactedValue)

	return controllerSecretOptionPattern.ReplaceAllLiteralString(text, "dhchap_ctrl_secret="+redactedValue)
}
