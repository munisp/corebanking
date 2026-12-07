package hsm

import (
	"testing"
)

func TestPackUnpackPINBlockFormat0(t *testing.T) {
	tests := []struct {
		pin string
		pan string
	}{
		{"1234", "5399123456789012"},
		{"567890", "4061123456789012"},
		{"9999", "5399123456789012"},
	}
	for _, tc := range tests {
		block, err := packPINBlock(tc.pin, 0, tc.pan)
		if err != nil {
			t.Fatalf("packPINBlock(%q, 0, %q) failed: %v", tc.pin, tc.pan, err)
		}
		t.Logf("packed block for %q: %02X", tc.pin, block)
		got, err := unpackPINBlock(block, 0, tc.pan)
		if err != nil {
			t.Fatalf("unpackPINBlock(%q, 0, %q) failed: %v", tc.pin, tc.pan, err)
		}
		if got != tc.pin {
			t.Errorf("round-trip failed: got %q want %q", got, tc.pin)
		}
	}
}

func TestPackUnpackPINBlockFormat3(t *testing.T) {
	pin := "4321"
	pan := "5399987654321098"
	block, err := packPINBlock(pin, 3, pan)
	if err != nil {
		t.Fatalf("pack failed: %v", err)
	}
	got, err := unpackPINBlock(block, 3, pan)
	if err != nil {
		t.Fatalf("unpack failed: %v", err)
	}
	if got != pin {
		t.Errorf("round-trip failed: got %q want %q", got, pin)
	}
}

func TestPINBlockInvalidPAN(t *testing.T) {
	_, err := packPINBlock("1234", 0, "123") // too short
	if err == nil {
		t.Error("expected error for short PAN")
	}
}

func TestPINBlockInvalidPIN(t *testing.T) {
	_, err := packPINBlock("12", 0, "5399123456789012") // too short
	if err != ErrInvalidPIN {
		t.Errorf("expected ErrInvalidPIN, got %v", err)
	}
	_, err = packPINBlock("1234567890123", 0, "5399123456789012") // too long
	if err != ErrInvalidPIN {
		t.Errorf("expected ErrInvalidPIN, got %v", err)
	}
}
