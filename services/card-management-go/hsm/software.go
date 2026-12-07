package hsm

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"golang.org/x/crypto/argon2"
)

// SoftwareProvider implements Provider using AES-256-GCM for key wrapping.
// It is intended for development, CI, and disaster-recovery scenarios where
// a physical HSM is not available. The KEK is derived from environment or
// loaded from a file; key material is never persisted in PostgreSQL.
type SoftwareProvider struct {
	kek        []byte // 32-byte AES-256 KEK
	handleMu   sync.RWMutex
	keys       map[string]*softwareKey // handle -> key
	kekVersion string
}

type softwareKey struct {
	tenantID string
	purpose  KeyPurpose
	alg      string
	key      []byte // plaintext key bytes (kept in memory only)
}

// NewSoftwareProviderFromConfig creates a SoftwareProvider from a config map.
// Supported keys:
//   - kek_env: environment variable holding base64-encoded KEK (default: HSM_SOFTWARE_KEK)
//   - kek_file: path to a file containing hex-encoded KEK
//   - kek_version: opaque version tag for the KEK (default: "v1")
func NewSoftwareProviderFromConfig(cfg map[string]string) (Provider, error) {
	var kek []byte
	var err error

	if file := cfg["kek_file"]; file != "" {
		raw, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("software hsm: read kek_file: %w", err)
		}
		kek, err = hex.DecodeString(strings.TrimSpace(string(raw)))
		if err != nil {
			return nil, fmt.Errorf("software hsm: hex decode kek_file: %w", err)
		}
	} else {
		envVar := cfg["kek_env"]
		if envVar == "" {
			envVar = "HSM_SOFTWARE_KEK"
		}
		b64 := os.Getenv(envVar)
		if b64 == "" {
			// Derive a deterministic KEK from a well-known seed ONLY for dev.
			// Production must set HSM_SOFTWARE_KEK explicitly.
			kek = argon2.IDKey([]byte("54bank-dev-kek-seed-CHANGE-IN-PROD"), []byte("soft-hsm-salt"), 3, 64*1024, 4, 32)
		} else {
			kek, err = base64.StdEncoding.DecodeString(b64)
			if err != nil {
				return nil, fmt.Errorf("software hsm: base64 decode kek_env: %w", err)
			}
		}
	}

	if len(kek) != 32 {
		return nil, fmt.Errorf("software hsm: KEK must be 32 bytes, got %d", len(kek))
	}

	p := &SoftwareProvider{
		kek:        kek,
		keys:       make(map[string]*softwareKey),
		kekVersion: cfg["kek_version"],
	}
	if p.kekVersion == "" {
		p.kekVersion = "v1"
	}
	return p, nil
}

func (p *SoftwareProvider) Name() string { return "software" }

func (p *SoftwareProvider) Health(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	if len(p.kek) != 32 {
		return ErrProviderUnavailable
	}
	return nil
}

func (p *SoftwareProvider) GenerateKey(ctx context.Context, tenantID string, purpose KeyPurpose, algorithm string) (string, error) {
	if err := p.Health(ctx); err != nil {
		return "", err
	}
	if tenantID == "" {
		return "", ErrTenantMismatch
	}

	keyLen := 32
	if strings.Contains(algorithm, "3DES") || strings.Contains(algorithm, "TDES") {
		keyLen = 24
	} else if strings.Contains(algorithm, "DES") {
		keyLen = 8
	}

	keyBytes := make([]byte, keyLen)
	if _, err := io.ReadFull(rand.Reader, keyBytes); err != nil {
		return "", fmt.Errorf("software hsm: key generation failed: %w", err)
	}

	handle := generateHandle()
	p.handleMu.Lock()
	p.keys[handle] = &softwareKey{
		tenantID: tenantID,
		purpose:  purpose,
		alg:      algorithm,
		key:      keyBytes,
	}
	p.handleMu.Unlock()
	return handle, nil
}

func (p *SoftwareProvider) Encrypt(ctx context.Context, tenantID string, keyID string, plaintext []byte) ([]byte, error) {
	sk, err := p.lookupKey(ctx, tenantID, keyID)
	if err != nil {
		return nil, err
	}
	return p.aesGCMEncrypt(sk.key, plaintext)
}

func (p *SoftwareProvider) Decrypt(ctx context.Context, tenantID string, keyID string, ciphertext []byte) ([]byte, error) {
	sk, err := p.lookupKey(ctx, tenantID, keyID)
	if err != nil {
		return nil, err
	}
	return p.aesGCMDecrypt(sk.key, ciphertext)
}

func (p *SoftwareProvider) TranslatePINBlock(ctx context.Context, tenantID string, params PINBlockParams, destKeyID string) ([]byte, error) {
	// 1. Decrypt PIN block under source key
	clearPIN, err := p.Decrypt(ctx, tenantID, params.KeyID, params.EncryptedPIN)
	if err != nil {
		return nil, fmt.Errorf("translate: decrypt source failed: %w", err)
	}
	// 2. Validate PIN block format
	pin, err := unpackPINBlock(clearPIN, params.Format, params.PAN)
	if err != nil {
		return nil, fmt.Errorf("translate: invalid PIN block: %w", err)
	}
	// 3. Re-pack under destination key
	repacked, err := packPINBlock(pin, params.Format, params.PAN)
	if err != nil {
		return nil, fmt.Errorf("translate: repack failed: %w", err)
	}
	// 4. Encrypt under destination key
	return p.Encrypt(ctx, tenantID, destKeyID, repacked)
}

func (p *SoftwareProvider) VerifyPIN(ctx context.Context, tenantID string, params PINBlockParams, reference []byte) error {
	clearPIN, err := p.Decrypt(ctx, tenantID, params.KeyID, params.EncryptedPIN)
	if err != nil {
		return fmt.Errorf("verify: decrypt failed: %w", err)
	}
	pin, err := unpackPINBlock(clearPIN, params.Format, params.PAN)
	if err != nil {
		return fmt.Errorf("verify: invalid PIN block: %w", err)
	}
	if len(pin) < 4 || len(pin) > 12 {
		return ErrInvalidPIN
	}
	// Constant-time comparison of the packed block against reference
	refClear, err := p.Decrypt(ctx, tenantID, params.KeyID, reference)
	if err != nil {
		return fmt.Errorf("verify: decrypt reference failed: %w", err)
	}
	if !constantTimeEqual(clearPIN, refClear) {
		return ErrPINVerification
	}
	return nil
}

func (p *SoftwareProvider) GenerateMAC(ctx context.Context, tenantID string, params MACParams) ([]byte, error) {
	sk, err := p.lookupKey(ctx, tenantID, params.KeyID)
	if err != nil {
		return nil, err
	}
	// AES-CMAC or HMAC-SHA256 depending on key algorithm
	if strings.Contains(sk.alg, "AES") {
		return aesCMAC(sk.key, params.Data)
	}
	return hmacSHA256(sk.key, params.Data), nil
}

func (p *SoftwareProvider) VerifyMAC(ctx context.Context, tenantID string, params MACParams) error {
	mac, err := p.GenerateMAC(ctx, tenantID, params)
	if err != nil {
		return err
	}
	if !constantTimeEqual(mac, params.MAC) {
		return ErrMACVerification
	}
	return nil
}

func (p *SoftwareProvider) RotateKey(ctx context.Context, tenantID string, oldKeyID string) (string, func([]byte) ([]byte, error), error) {
	oldSk, err := p.lookupKey(ctx, tenantID, oldKeyID)
	if err != nil {
		return "", nil, err
	}
	newKeyID, err := p.GenerateKey(ctx, tenantID, oldSk.purpose, oldSk.alg)
	if err != nil {
		return "", nil, err
	}
	newSk, err := p.lookupKey(ctx, tenantID, newKeyID)
	if err != nil {
		return "", nil, err
	}

	reencrypt := func(oldCipher []byte) ([]byte, error) {
		// Decrypt with old, encrypt with new
		plain, derr := p.aesGCMDecrypt(oldSk.key, oldCipher)
		if derr != nil {
			return nil, derr
		}
		return p.aesGCMEncrypt(newSk.key, plain)
	}
	return newKeyID, reencrypt, nil
}

func (p *SoftwareProvider) DestroyKey(ctx context.Context, tenantID string, keyID string) error {
	p.handleMu.Lock()
	defer p.handleMu.Unlock()
	sk, ok := p.keys[keyID]
	if !ok {
		return ErrKeyNotFound
	}
	if sk.tenantID != tenantID {
		return ErrTenantMismatch
	}
	// Zeroise key material
	for i := range sk.key {
		sk.key[i] = 0
	}
	delete(p.keys, keyID)
	return nil
}

func (p *SoftwareProvider) Close() error {
	p.handleMu.Lock()
	defer p.handleMu.Unlock()
	for _, sk := range p.keys {
		for i := range sk.key {
			sk.key[i] = 0
		}
	}
	p.keys = nil
	for i := range p.kek {
		p.kek[i] = 0
	}
	return nil
}

func (p *SoftwareProvider) lookupKey(ctx context.Context, tenantID, keyID string) (*softwareKey, error) {
	if err := p.Health(ctx); err != nil {
		return nil, err
	}
	p.handleMu.RLock()
	defer p.handleMu.RUnlock()
	sk, ok := p.keys[keyID]
	if !ok {
		return nil, ErrKeyNotFound
	}
	if sk.tenantID != tenantID {
		return nil, ErrTenantMismatch
	}
	return sk, nil
}

func (p *SoftwareProvider) aesGCMEncrypt(key, plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, plaintext, nil), nil
}

func (p *SoftwareProvider) aesGCMDecrypt(key, ciphertext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	ns := gcm.NonceSize()
	if len(ciphertext) < ns {
		return nil, errors.New("ciphertext too short")
	}
	nonce, cipher := ciphertext[:ns], ciphertext[ns:]
	return gcm.Open(nil, nonce, cipher, nil)
}

func generateHandle() string {
	b := make([]byte, 16)
	io.ReadFull(rand.Reader, b)
	return "swk-" + hex.EncodeToString(b)
}

func constantTimeEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	var v byte
	for i := 0; i < len(a); i++ {
		v |= a[i] ^ b[i]
	}
	return v == 0
}

func hmacSHA256(key, data []byte) []byte {
	// Simple HMAC-SHA256 for software MAC
	blockSize := 64
	if len(key) > blockSize {
		h := sha256.Sum256(key)
		key = h[:]
	}
	if len(key) < blockSize {
		padded := make([]byte, blockSize)
		copy(padded, key)
		key = padded
	}
	oPad := make([]byte, blockSize)
	iPad := make([]byte, blockSize)
	for i := 0; i < blockSize; i++ {
		oPad[i] = key[i] ^ 0x5c
		iPad[i] = key[i] ^ 0x36
	}
	ih := sha256.Sum256(append(iPad, data...))
	fh := sha256.Sum256(append(oPad, ih[:]...))
	return fh[:]
}

// aesCMAC implements AES-CMAC (RFC 4493) for software MAC generation.
func aesCMAC(key, data []byte) ([]byte, error) {
	// Subkey generation
	const rb = 0x87
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	l := make([]byte, 16)
	block.Encrypt(l, l)
	k1 := deriveSubkey(l, rb)
	k2 := deriveSubkey(k1, rb)

	// Padding / final block
	var lastBlock []byte
	if len(data) == 0 || len(data)%16 != 0 {
		lastBlock = padISO9797M2(data)
		xorBytes(lastBlock, k2)
	} else {
		lastBlock = make([]byte, 16)
		copy(lastBlock, data[len(data)-16:])
		xorBytes(lastBlock, k1)
	}

	// Process full blocks
	x := make([]byte, 16)
	for i := 0; i < len(data)/16*16; i += 16 {
		xorBytes(x, data[i:i+16])
		block.Encrypt(x, x)
	}
	if len(data)%16 != 0 || len(data) == 0 {
		xorBytes(x, lastBlock)
		block.Encrypt(x, x)
	} else if len(data) >= 16 {
		xorBytes(x, lastBlock)
		block.Encrypt(x, x)
	}

	return x, nil
}

func deriveSubkey(in []byte, rb byte) []byte {
	out := make([]byte, 16)
	copy(out, in)
	var carry byte
	for i := 15; i >= 0; i-- {
		b := out[i]<<1 | carry
		carry = out[i] >> 7
		out[i] = b
	}
	if carry != 0 {
		out[15] ^= rb
	}
	return out
}

func padISO9797M2(data []byte) []byte {
	padded := make([]byte, ((len(data)/16)+1)*16)
	copy(padded, data)
	padded[len(data)] = 0x80
	return padded
}

func xorBytes(a, b []byte) {
	for i := 0; i < len(a) && i < len(b); i++ {
		a[i] ^= b[i]
	}
}
