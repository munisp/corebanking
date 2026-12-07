package hsm

import (
	"bytes"
	"crypto/rand"
	"testing"
)

func TestShamirRoundTrip(t *testing.T) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatalf("random read: %v", err)
	}

	shares, err := shamirSplit(secret, 5, 3)
	if err != nil {
		t.Fatalf("split: %v", err)
	}
	if len(shares) != 5 {
		t.Fatalf("expected 5 shares, got %d", len(shares))
	}

	// 3-of-5 should reconstruct
	reconstructed, err := shamirReconstruct(shares[:3])
	if err != nil {
		t.Fatalf("reconstruct with 3 shares: %v", err)
	}
	if !bytes.Equal(reconstructed, secret) {
		t.Fatalf("reconstructed secret mismatch")
	}

	// Different 3 shares should also reconstruct
	reconstructed2, err := shamirReconstruct(shares[2:5])
	if err != nil {
		t.Fatalf("reconstruct with shares 3-5: %v", err)
	}
	if !bytes.Equal(reconstructed2, secret) {
		t.Fatalf("reconstructed secret mismatch (shares 3-5)")
	}
}

func TestShamirMMinusOneFails(t *testing.T) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatalf("random read: %v", err)
	}

	shares, err := shamirSplit(secret, 5, 3)
	if err != nil {
		t.Fatalf("split: %v", err)
	}

	// 2-of-5 should NOT reconstruct the secret
	reconstructed, err := shamirReconstruct(shares[:2])
	if err != nil {
		t.Fatalf("reconstruct with 2 shares should not error, got: %v", err)
	}
	if bytes.Equal(reconstructed, secret) {
		t.Fatalf("2 shares should NOT reconstruct the secret")
	}
}

func TestShamirShareUniqueness(t *testing.T) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatalf("random read: %v", err)
	}

	shares, err := shamirSplit(secret, 5, 3)
	if err != nil {
		t.Fatalf("split: %v", err)
	}

	seen := make(map[string]bool)
	for i, sh := range shares {
		key := string(sh.Value)
		if seen[key] {
			t.Fatalf("share %d is not unique", i)
		}
		seen[key] = true
		if sh.Index == 0 {
			t.Fatalf("share %d has invalid index 0", i)
		}
	}
}

func TestShamirComponentRoundTrip(t *testing.T) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatalf("random read: %v", err)
	}

	shares, err := shamirSplit(secret, 3, 2)
	if err != nil {
		t.Fatalf("split: %v", err)
	}

	var components []CustodianComponent
	for i, sh := range shares {
		components = append(components, shareToComponent(i, sh))
	}

	// Convert back
	var recovered []ShamirShare
	for _, c := range components {
		sh, err := componentToShare(c)
		if err != nil {
			t.Fatalf("componentToShare: %v", err)
		}
		recovered = append(recovered, sh)
	}

	reconstructed, err := shamirReconstruct(recovered)
	if err != nil {
		t.Fatalf("reconstruct: %v", err)
	}
	if !bytes.Equal(reconstructed, secret) {
		t.Fatalf("component round-trip failed")
	}
}

func TestShamirChecksumMismatch(t *testing.T) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatalf("random read: %v", err)
	}

	shares, err := shamirSplit(secret, 3, 2)
	if err != nil {
		t.Fatalf("split: %v", err)
	}

	comp := shareToComponent(0, shares[0])
	comp.ShareHex = comp.ShareHex[:len(comp.ShareHex)-2] + "00" // corrupt
	_, err = componentToShare(comp)
	if err == nil {
		t.Fatalf("expected checksum mismatch error")
	}
}
