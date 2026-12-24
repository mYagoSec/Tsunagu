package runtimeid

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
)

// New returns a locally generated RFC 4122 version 4 UUID.
func New() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16]), nil
}


// IsValid reports whether value is an RFC 4122 version 4 UUID.
func IsValid(value string) bool {
	if len(value) != 36 || value[8] != '-' || value[13] != '-' || value[18] != '-' || value[23] != '-' { return false }
	raw, err := hex.DecodeString(strings.ReplaceAll(value, "-", ""))
	if err != nil || len(raw) != 16 { return false }
	return raw[6]>>4 == 4 && raw[8]&0xc0 == 0x80
}
