package sync

import (
	"fmt"

	"tsunagu/backend/internal/db/sqlcgen"
	"tsunagu/backend/internal/runtimeid"
)

// RuntimeExtensionBaseID selects the persisted per-installation runtime ID,
// falling back to ext-<rowID> only for legacy databases without runtime_id.
func RuntimeExtensionBaseID(extension sqlcgen.Extension) string {
	if extension.ID <= 0 {
		return ""
	}
	if extension.RuntimeID != "" {
		if !runtimeid.IsValid(extension.RuntimeID) {
			return ""
		}
		return extension.RuntimeID
	}
	return sandboxExtensionID(extension.ID, 0)
}

// RuntimeExtensionIDForExtension adds the source-variant suffix to the stable
// local runtime ID. The package name is never used as an identity.
func RuntimeExtensionIDForExtension(extension sqlcgen.Extension, sourceID int64) string {
	base := RuntimeExtensionBaseID(extension)
	if base == "" || sourceID <= 0 {
		return base
	}
	return fmt.Sprintf("%s@%d", base, sourceID)
}
