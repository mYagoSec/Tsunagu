package runtimeid

import (
	"encoding/hex"
	"strings"
	"testing"
)

func TestNewReturnsUniqueRFC4122Version4UUID(t *testing.T) {
	first, err := New()
	if err != nil {
		t.Fatalf("generate first UUID: %v", err)
	}
	second, err := New()
	if err != nil {
		t.Fatalf("generate second UUID: %v", err)
	}
	if first == second {
		t.Fatalf("two generated UUIDs collided: %q", first)
	}
	parts := strings.Split(first, "-")
	if len(parts) != 5 || len(parts[0]) != 8 || len(parts[1]) != 4 || len(parts[2]) != 4 || len(parts[3]) != 4 || len(parts[4]) != 12 {
		t.Fatalf("generated UUID has invalid shape: %q", first)
	}
	raw, err := hex.DecodeString(strings.Join(parts, ""))
	if err != nil {
		t.Fatalf("decode generated UUID: %v", err)
	}
	if raw[6]>>4 != 4 {
		t.Fatalf("UUID version = %d, want 4", raw[6]>>4)
	}
	if raw[8]&0xc0 != 0x80 {
		t.Fatalf("UUID variant bits = %08b, want RFC 4122 variant", raw[8])
	}
}


func TestIsValidRequiresRFC4122Version4UUID(t *testing.T) {
	valid := "8b24a6af-3d2e-4a43-8d2d-28f9b9b2edaa"
	if !IsValid(valid) { t.Fatalf("IsValid(%q) = false, want true", valid) }
	for _, invalid := range []string{"", "ext-42", "8b24a6af3d2e4a438d2d28f9b9b2edaa", "8b24a6af-3d2e-1a43-8d2d-28f9b9b2edaa", "8b24a6af-3d2e-4a43-0d2d-28f9b9b2edaa", "8b24a6af-3d2e-4a43-8d2d-28f9b9b2edag"} {
		if IsValid(invalid) { t.Errorf("IsValid(%q) = true, want false", invalid) }
	}
}
