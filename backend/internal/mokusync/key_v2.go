package mokusync

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"tsunagu/backend/internal/repository"
)

const (
	sourceIdentityV2Prefix  = syncIdentityV2Prefix + "source:"
	chapterIdentityV2Prefix = syncIdentityV2Prefix + "chapter:"
	maxIdentityV2KeyLength  = 64 << 10
)

// SourceIdentityV2 is the cross-device identity of one source owned by one repository.
// Local SQLite IDs and runtime IDs are deliberately excluded.
type SourceIdentityV2 struct {
	RepositoryKey string
	PackageName   string
	SourceID      int64
	ExternalID    string
}

// encodeSourceIdentityV2 serializes a canonical tuple rather than joining free-form fields.
// Raw URL-safe base64 keeps the key safe inside CRDT keys, SQL text, and JSON.
func encodeSourceIdentityV2(identity SourceIdentityV2) (string, error) {
	if err := validateRepositoryKey(identity.RepositoryKey); err != nil {
		return "", err
	}
	if err := validateIdentityText("package name", identity.PackageName, false); err != nil {
		return "", err
	}
	if identity.SourceID <= 0 {
		return "", errors.New("source ID must be positive")
	}
	if err := validateIdentityText("source external ID", identity.ExternalID, false); err != nil {
		return "", err
	}
	return encodeIdentityTuple(sourceIdentityV2Prefix, []string{
		identity.RepositoryKey,
		identity.PackageName,
		strconv.FormatInt(identity.SourceID, 10),
		identity.ExternalID,
	})
}

func decodeSourceIdentityV2(key string) (SourceIdentityV2, error) {
	fields, err := decodeIdentityTuple(sourceIdentityV2Prefix, key, 4)
	if err != nil {
		return SourceIdentityV2{}, err
	}
	sourceID, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || sourceID <= 0 || strconv.FormatInt(sourceID, 10) != fields[2] {
		return SourceIdentityV2{}, errors.New("source identity v2 contains a non-canonical source ID")
	}
	identity := SourceIdentityV2{
		RepositoryKey: fields[0],
		PackageName:   fields[1],
		SourceID:      sourceID,
		ExternalID:    fields[3],
	}
	if err := validateRepositoryKey(identity.RepositoryKey); err != nil {
		return SourceIdentityV2{}, err
	}
	if err := validateIdentityText("package name", identity.PackageName, false); err != nil {
		return SourceIdentityV2{}, err
	}
	if err := validateIdentityText("source external ID", identity.ExternalID, false); err != nil {
		return SourceIdentityV2{}, err
	}
	return identity, nil
}

// encodeChapterIdentityV2 binds a chapter external ID to the complete source identity.
// Embedding the already canonical source key avoids introducing another delimiter.
func encodeChapterIdentityV2(sourceKey, chapterExternalID string) (string, error) {
	if _, err := decodeSourceIdentityV2(sourceKey); err != nil {
		return "", fmt.Errorf("invalid source identity for chapter: %w", err)
	}
	if err := validateIdentityText("chapter external ID", chapterExternalID, false); err != nil {
		return "", err
	}
	return encodeIdentityTuple(chapterIdentityV2Prefix, []string{sourceKey, chapterExternalID})
}

func decodeChapterIdentityV2(key string) (sourceKey, chapterExternalID string, err error) {
	fields, err := decodeIdentityTuple(chapterIdentityV2Prefix, key, 2)
	if err != nil {
		return "", "", err
	}
	if _, err := decodeSourceIdentityV2(fields[0]); err != nil {
		return "", "", fmt.Errorf("invalid source identity in chapter key: %w", err)
	}
	if err := validateIdentityText("chapter external ID", fields[1], false); err != nil {
		return "", "", err
	}
	return fields[0], fields[1], nil
}

func encodeIdentityTuple(prefix string, fields []string) (string, error) {
	raw, err := json.Marshal(fields)
	if err != nil {
		return "", fmt.Errorf("encode sync identity tuple: %w", err)
	}
	key := prefix + base64.RawURLEncoding.EncodeToString(raw)
	if len(key) > maxIdentityV2KeyLength {
		return "", errors.New("sync identity exceeds the maximum key length")
	}
	return key, nil
}

func decodeIdentityTuple(prefix, key string, fieldCount int) ([]string, error) {
	if len(key) > maxIdentityV2KeyLength {
		return nil, errors.New("sync identity exceeds the maximum key length")
	}
	if !strings.HasPrefix(key, prefix) {
		return nil, errors.New("sync identity has an unsupported version or kind")
	}
	encoded := strings.TrimPrefix(key, prefix)
	if encoded == "" {
		return nil, errors.New("sync identity payload is empty")
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("decode sync identity payload: %w", err)
	}
	if base64.RawURLEncoding.EncodeToString(raw) != encoded {
		return nil, errors.New("sync identity payload is not canonical base64url")
	}
	if !utf8.Valid(raw) {
		return nil, errors.New("sync identity payload is not valid UTF-8")
	}
	var fields []string
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("decode sync identity tuple: %w", err)
	}
	if len(fields) != fieldCount {
		return nil, fmt.Errorf("sync identity tuple has %d fields, want %d", len(fields), fieldCount)
	}
	canonical, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("re-encode sync identity tuple: %w", err)
	}
	if !bytes.Equal(canonical, raw) {
		return nil, errors.New("sync identity tuple is not canonical JSON")
	}
	return fields, nil
}

func validateRepositoryKey(key string) error {
	if key == repository.SideloadRepositoryKey {
		return nil
	}
	const prefix = "repo:v1:"
	if !strings.HasPrefix(key, prefix) || len(key) != len(prefix)+64 {
		return errors.New("repository key must be a canonical repo:v1 hash or the sideload namespace")
	}
	digest := strings.TrimPrefix(key, prefix)
	decoded, err := hex.DecodeString(digest)
	if err != nil || len(decoded) != 32 || strings.ToLower(digest) != digest {
		return errors.New("repository key must contain a lowercase SHA-256 digest")
	}
	return nil
}

func validateIdentityText(label, value string, allowEmpty bool) error {
	if !utf8.ValidString(value) {
		return fmt.Errorf("%s is not valid UTF-8", label)
	}
	if (!allowEmpty && value == "") || strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s is empty", label)
	}
	if strings.TrimSpace(value) != value {
		return fmt.Errorf("%s has leading or trailing whitespace", label)
	}
	if strings.ContainsRune(value, '\x00') {
		return fmt.Errorf("%s contains a NUL byte", label)
	}
	return nil
}
