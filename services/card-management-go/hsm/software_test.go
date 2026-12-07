package hsm

import (
	"context"
	"testing"
)

func TestSoftwareProviderEncryptDecrypt(t *testing.T) {
	p, err := NewSoftwareProviderFromConfig(map[string]string{})
	if err != nil {
		t.Fatalf("create provider: %v", err)
	}
	defer p.Close()

	ctx := context.Background()
	keyID, err := p.GenerateKey(ctx, "t1", PurposePINBlock, "AES-256")
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}

	plain := []byte("sensitive-data-12345")
	cipher, err := p.Encrypt(ctx, "t1", keyID, plain)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	dec, err := p.Decrypt(ctx, "t1", keyID, cipher)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if string(dec) != string(plain) {
		t.Errorf("round-trip mismatch: got %q want %q", dec, plain)
	}
}

func TestSoftwareProviderTenantIsolation(t *testing.T) {
	p, _ := NewSoftwareProviderFromConfig(map[string]string{})
	defer p.Close()

	ctx := context.Background()
	keyID, _ := p.GenerateKey(ctx, "tenant-a", PurposeMAC, "AES-256")

	_, err := p.Decrypt(ctx, "tenant-b", keyID, []byte("x"))
	if err != ErrTenantMismatch {
		t.Errorf("expected tenant mismatch, got %v", err)
	}
}

func TestSoftwareProviderDestroyKey(t *testing.T) {
	p, _ := NewSoftwareProviderFromConfig(map[string]string{})
	defer p.Close()

	ctx := context.Background()
	keyID, _ := p.GenerateKey(ctx, "t1", PurposePINBlock, "AES-256")

	if err := p.DestroyKey(ctx, "t1", keyID); err != nil {
		t.Fatalf("destroy: %v", err)
	}
	_, err := p.Encrypt(ctx, "t1", keyID, []byte("x"))
	if err != ErrKeyNotFound {
		t.Errorf("expected key not found after destroy, got %v", err)
	}
}

func TestSoftwareProviderHealth(t *testing.T) {
	p, _ := NewSoftwareProviderFromConfig(map[string]string{})
	defer p.Close()

	if err := p.Health(context.Background()); err != nil {
		t.Errorf("health check failed: %v", err)
	}
}

func TestSoftwareProviderMAC(t *testing.T) {
	p, _ := NewSoftwareProviderFromConfig(map[string]string{})
	defer p.Close()

	ctx := context.Background()
	keyID, _ := p.GenerateKey(ctx, "t1", PurposeMAC, "AES-256")
	data := []byte("mac-test-data")

	mac1, err := p.GenerateMAC(ctx, "t1", MACParams{Data: data, KeyID: keyID})
	if err != nil {
		t.Fatalf("generate mac: %v", err)
	}
	mac2, err := p.GenerateMAC(ctx, "t1", MACParams{Data: data, KeyID: keyID})
	if err != nil {
		t.Fatalf("generate mac 2: %v", err)
	}
	if string(mac1) != string(mac2) {
		t.Error("MAC not deterministic for same data")
	}

	if err := p.VerifyMAC(ctx, "t1", MACParams{Data: data, KeyID: keyID, MAC: mac1}); err != nil {
		t.Errorf("verify mac failed: %v", err)
	}

	badMAC := append([]byte(nil), mac1...)
	badMAC[0] ^= 0xFF
	if err := p.VerifyMAC(ctx, "t1", MACParams{Data: data, KeyID: keyID, MAC: badMAC}); err != ErrMACVerification {
		t.Errorf("expected MAC verification failure, got %v", err)
	}
}

func TestSoftwareProviderTranslatePINBlock(t *testing.T) {
	p, _ := NewSoftwareProviderFromConfig(map[string]string{})
	defer p.Close()

	ctx := context.Background()
	srcKey, _ := p.GenerateKey(ctx, "t1", PurposePINBlock, "AES-256")
	dstKey, _ := p.GenerateKey(ctx, "t1", PurposePINBlock, "AES-256")

	pin := "9876"
	pan := "4061123456789012"
	srcEnc, _ := FormatPINBlockForStorage(ctx, p, "t1", srcKey, pin, pan, 0)

	translated, err := p.TranslatePINBlock(ctx, "t1", PINBlockParams{
		Format:       0,
		PAN:          pan,
		EncryptedPIN: srcEnc,
		KeyID:        srcKey,
	}, dstKey)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}

	if err := VerifyClearPIN(ctx, p, "t1", dstKey, pin, pan, 0, translated); err != nil {
		t.Errorf("verify translated: %v", err)
	}
}

func TestSoftwareProviderRotateKey(t *testing.T) {
	p, _ := NewSoftwareProviderFromConfig(map[string]string{})
	defer p.Close()

	ctx := context.Background()
	oldKey, _ := p.GenerateKey(ctx, "t1", PurposePINBlock, "AES-256")
	plain := []byte("rotation-test")
	oldCipher, _ := p.Encrypt(ctx, "t1", oldKey, plain)

	newKey, reencrypt, err := p.RotateKey(ctx, "t1", oldKey)
	if err != nil {
		t.Fatalf("rotate: %v", err)
	}
	if newKey == "" {
		t.Fatal("newKey empty")
	}

	newCipher, err := reencrypt(oldCipher)
	if err != nil {
		t.Fatalf("reencrypt: %v", err)
	}

	dec, err := p.Decrypt(ctx, "t1", newKey, newCipher)
	if err != nil {
		t.Fatalf("decrypt after rotation: %v", err)
	}
	if string(dec) != string(plain) {
		t.Errorf("rotation data mismatch")
	}
}
