package titles

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// SourceKeyV2 identifies one source entry independently of the local SQLite
// row ID. It is deliberately separate from Key, which remains the frozen V1
// packageName/externalID format used by existing Moku Sync peers and titles.
func SourceKeyV2(repositoryKey, packageName string, sourceID int64, externalID string) (string, error) {
	if err := validateSourceIdentityV2(repositoryKey, packageName, sourceID, externalID); err != nil {
		return "", err
	}
	return encodeIdentityKeyV2("source", repositoryKey, packageName, strconv.FormatInt(sourceID, 10), externalID)
}

// ChapterKeyV2 identifies a chapter under its complete repository-scoped source
// identity. No delimiter-based concatenation is used for any free-form field.
func ChapterKeyV2(repositoryKey, packageName string, sourceID int64, externalID, chapterExternalID string) (string, error) {
	if err := validateSourceIdentityV2(repositoryKey, packageName, sourceID, externalID); err != nil {
		return "", err
	}
	if strings.TrimSpace(chapterExternalID) == "" {
		return "", fmt.Errorf("chapter identity v2 requires a chapter external ID")
	}
	return encodeIdentityKeyV2(
		"chapter",
		repositoryKey,
		packageName,
		strconv.FormatInt(sourceID, 10),
		externalID,
		chapterExternalID,
	)
}

func validateSourceIdentityV2(repositoryKey, packageName string, sourceID int64, externalID string) error {
	switch {
	case strings.TrimSpace(repositoryKey) == "":
		return fmt.Errorf("source identity v2 requires a repository key")
	case strings.TrimSpace(packageName) == "":
		return fmt.Errorf("source identity v2 requires a package name")
	case sourceID <= 0:
		return fmt.Errorf("source identity v2 requires a positive source ID")
	case strings.TrimSpace(externalID) == "":
		return fmt.Errorf("source identity v2 requires an external ID")
	default:
		return nil
	}
}

// encodeIdentityKeyV2 stores a version byte, field count and length-prefixed
// UTF-8 fields, then uses unpadded base64url. Field boundaries remain
// unambiguous even when IDs contain separators, punctuation or Unicode.
func encodeIdentityKeyV2(kind string, fields ...string) (string, error) {
	if len(fields) > math.MaxUint8 {
		return "", fmt.Errorf("identity v2 has too many fields: %d", len(fields))
	}

	var payload bytes.Buffer
	payload.WriteByte(2)
	payload.WriteByte(byte(len(fields)))
	for _, field := range fields {
		if uint64(len(field)) > math.MaxUint32 {
			return "", fmt.Errorf("identity v2 field is too large")
		}
		var length [4]byte
		binary.BigEndian.PutUint32(length[:], uint32(len(field)))
		payload.Write(length[:])
		payload.WriteString(field)
	}

	return "moku:sync:v2:" + kind + ":" + base64.RawURLEncoding.EncodeToString(payload.Bytes()), nil
}
