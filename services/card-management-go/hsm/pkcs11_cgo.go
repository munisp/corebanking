//go:build cgo

package hsm

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/miekg/pkcs11"
)

// PKCS11Provider implements Provider using a real PKCS#11 HSM via miekg/pkcs11.
// All key material remains inside the HSM (CKA_SENSITIVE=TRUE, CKA_EXTRACTABLE=FALSE).
type PKCS11Provider struct {
	ctx      *pkcs11.Ctx
	slotID   uint
	pin      string
	labelPfx string

	handleMu sync.RWMutex
	handles  map[string]pkcs11.ObjectHandle // our handle -> HSM object handle
}

// NewPKCS11ProviderFromConfig creates a PKCS11Provider from a config map.
// Supports keys: lib, slot, pin, key_label.
func NewPKCS11ProviderFromConfig(cfg map[string]string) (Provider, error) {
	lib := cfg["lib"]
	if lib == "" {
		lib = os.Getenv("HSM_PKCS11_LIB")
	}
	if lib == "" {
		return nil, fmt.Errorf("pkcs11: missing library path (config key 'lib' or env HSM_PKCS11_LIB)")
	}

	slotStr := cfg["slot"]
	if slotStr == "" {
		slotStr = os.Getenv("HSM_PKCS11_SLOT")
	}

	pin := cfg["pin"]
	if pin == "" {
		pin = os.Getenv("HSM_PKCS11_PIN")
	}

	labelPfx := cfg["key_label"]
	if labelPfx == "" {
		labelPfx = os.Getenv("HSM_PKCS11_KEY_LABEL")
	}
	if labelPfx == "" {
		labelPfx = "54bank"
	}

	ctx := pkcs11.New(lib)
	if ctx == nil {
		return nil, fmt.Errorf("pkcs11: failed to load library %s", lib)
	}
	if err := ctx.Initialize(); err != nil {
		return nil, fmt.Errorf("pkcs11: initialize failed: %w", err)
	}

	slots, err := ctx.GetSlotList(true)
	if err != nil {
		ctx.Destroy()
		return nil, fmt.Errorf("pkcs11: get slot list failed: %w", err)
	}
	if len(slots) == 0 {
		ctx.Destroy()
		return nil, fmt.Errorf("pkcs11: no slots with tokens found")
	}

	var slotID uint
	if slotStr != "" {
		// Try numeric slot index first
		if idx, err := strconv.Atoi(slotStr); err == nil && idx >= 0 && idx < len(slots) {
			slotID = slots[idx]
		} else {
			// Try match by token label
			found := false
			for _, s := range slots {
				info, err := ctx.GetTokenInfo(s)
				if err != nil {
					continue
				}
				if strings.TrimSpace(info.Label) == slotStr {
					slotID = s
					found = true
					break
				}
			}
			if !found {
				ctx.Destroy()
				return nil, fmt.Errorf("pkcs11: slot %q not found", slotStr)
			}
		}
	} else {
		slotID = slots[0]
	}

	p := &PKCS11Provider{
		ctx:      ctx,
		slotID:   slotID,
		pin:      pin,
		labelPfx: labelPfx,
		handles:  make(map[string]pkcs11.ObjectHandle),
	}

	// Validate by opening a session and logging in
	session, err := p.openSession()
	if err != nil {
		ctx.Destroy()
		return nil, err
	}
	p.closeSession(session)

	return p, nil
}

func (p *PKCS11Provider) Name() string { return "pkcs11" }

func (p *PKCS11Provider) Health(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	session, err := p.openSession()
	if err != nil {
		return fmt.Errorf("pkcs11 health: %w", err)
	}
	p.closeSession(session)
	return nil
}

func (p *PKCS11Provider) GenerateKey(ctx context.Context, tenantID string, purpose KeyPurpose, algorithm string) (string, error) {
	if err := p.Health(ctx); err != nil {
		return "", err
	}
	if tenantID == "" {
		return "", ErrTenantMismatch
	}

	session, err := p.openSession()
	if err != nil {
		return "", err
	}
	defer p.closeSession(session)

	var keyLen uint = 32
	if strings.Contains(algorithm, "3DES") || strings.Contains(algorithm, "TDES") {
		keyLen = 24
	} else if strings.Contains(algorithm, "DES") {
		keyLen = 8
	}

	label := fmt.Sprintf("%s-%s-%s-%s", p.labelPfx, tenantID, purpose, randomHex(8))
	template := []*pkcs11.Attribute{
		pkcs11.NewAttribute(pkcs11.CKA_CLASS, pkcs11.CKO_SECRET_KEY),
		pkcs11.NewAttribute(pkcs11.CKA_KEY_TYPE, pkcs11.CKK_AES),
		pkcs11.NewAttribute(pkcs11.CKA_VALUE_LEN, keyLen),
		pkcs11.NewAttribute(pkcs11.CKA_ENCRYPT, true),
		pkcs11.NewAttribute(pkcs11.CKA_DECRYPT, true),
		pkcs11.NewAttribute(pkcs11.CKA_SIGN, true),
		pkcs11.NewAttribute(pkcs11.CKA_VERIFY, true),
		pkcs11.NewAttribute(pkcs11.CKA_SENSITIVE, true),
		pkcs11.NewAttribute(pkcs11.CKA_EXTRACTABLE, false),
		pkcs11.NewAttribute(pkcs11.CKA_TOKEN, true),
		pkcs11.NewAttribute(pkcs11.CKA_LABEL, label),
	}

	obj, err := p.ctx.GenerateKey(session, []*pkcs11.Mechanism{pkcs11.NewMechanism(pkcs11.CKM_AES_KEY_GEN, nil)}, template)
	if err != nil {
		return "", fmt.Errorf("pkcs11 generate key: %w", err)
	}

	handle := "pkcs11-" + hex.EncodeToString([]byte(label)) + "-" + randomHex(8)
	p.handleMu.Lock()
	p.handles[handle] = obj
	p.handleMu.Unlock()
	return handle, nil
}

func (p *PKCS11Provider) Encrypt(ctx context.Context, tenantID string, keyID string, plaintext []byte) ([]byte, error) {
	obj, err := p.lookupObject(keyID)
	if err != nil {
		return nil, err
	}

	session, err := p.openSession()
	if err != nil {
		return nil, err
	}
	defer p.closeSession(session)

	nonce := make([]byte, 12)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	params := pkcs11.NewGCMParams(nonce, nil, 128)
	defer params.Free()

	if err := p.ctx.EncryptInit(session, []*pkcs11.Mechanism{pkcs11.NewMechanism(pkcs11.CKM_AES_GCM, params)}, obj); err != nil {
		return nil, fmt.Errorf("pkcs11 encrypt init: %w", err)
	}
	cipher, err := p.ctx.Encrypt(session, plaintext)
	if err != nil {
		return nil, fmt.Errorf("pkcs11 encrypt: %w", err)
	}

	// ciphertext = nonce || cipher (includes tag)
	return append(nonce, cipher...), nil
}

func (p *PKCS11Provider) Decrypt(ctx context.Context, tenantID string, keyID string, ciphertext []byte) ([]byte, error) {
	if len(ciphertext) < 12 {
		return nil, errors.New("ciphertext too short")
	}
	obj, err := p.lookupObject(keyID)
	if err != nil {
		return nil, err
	}

	session, err := p.openSession()
	if err != nil {
		return nil, err
	}
	defer p.closeSession(session)

	nonce, cipher := ciphertext[:12], ciphertext[12:]
	params := pkcs11.NewGCMParams(nonce, nil, 128)
	defer params.Free()

	if err := p.ctx.DecryptInit(session, []*pkcs11.Mechanism{pkcs11.NewMechanism(pkcs11.CKM_AES_GCM, params)}, obj); err != nil {
		return nil, fmt.Errorf("pkcs11 decrypt init: %w", err)
	}
	plain, err := p.ctx.Decrypt(session, cipher)
	if err != nil {
		return nil, fmt.Errorf("pkcs11 decrypt: %w", err)
	}
	return plain, nil
}

func (p *PKCS11Provider) TranslatePINBlock(ctx context.Context, tenantID string, params PINBlockParams, destKeyID string) ([]byte, error) {
	// Decrypt under source key
	clearPIN, err := p.Decrypt(ctx, tenantID, params.KeyID, params.EncryptedPIN)
	if err != nil {
		return nil, fmt.Errorf("translate: decrypt source failed: %w", err)
	}
	pin, err := unpackPINBlock(clearPIN, params.Format, params.PAN)
	if err != nil {
		return nil, fmt.Errorf("translate: invalid PIN block: %w", err)
	}
	repacked, err := packPINBlock(pin, params.Format, params.PAN)
	if err != nil {
		return nil, fmt.Errorf("translate: repack failed: %w", err)
	}
	return p.Encrypt(ctx, tenantID, destKeyID, repacked)
}

func (p *PKCS11Provider) VerifyPIN(ctx context.Context, tenantID string, params PINBlockParams, reference []byte) error {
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
	refClear, err := p.Decrypt(ctx, tenantID, params.KeyID, reference)
	if err != nil {
		return fmt.Errorf("verify: decrypt reference failed: %w", err)
	}
	if !constantTimeEqual(clearPIN, refClear) {
		return ErrPINVerification
	}
	return nil
}

func (p *PKCS11Provider) GenerateMAC(ctx context.Context, tenantID string, params MACParams) ([]byte, error) {
	obj, err := p.lookupObject(params.KeyID)
	if err != nil {
		return nil, err
	}

	session, err := p.openSession()
	if err != nil {
		return nil, err
	}
	defer p.closeSession(session)

	if err := p.ctx.SignInit(session, []*pkcs11.Mechanism{pkcs11.NewMechanism(pkcs11.CKM_AES_CMAC, nil)}, obj); err != nil {
		return nil, fmt.Errorf("pkcs11 cmac init: %w", err)
	}
	mac, err := p.ctx.Sign(session, params.Data)
	if err != nil {
		return nil, fmt.Errorf("pkcs11 cmac sign: %w", err)
	}
	return mac, nil
}

func (p *PKCS11Provider) VerifyMAC(ctx context.Context, tenantID string, params MACParams) error {
	mac, err := p.GenerateMAC(ctx, tenantID, params)
	if err != nil {
		return err
	}
	if !constantTimeEqual(mac, params.MAC) {
		return ErrMACVerification
	}
	return nil
}

func (p *PKCS11Provider) RotateKey(ctx context.Context, tenantID string, oldKeyID string) (string, func([]byte) ([]byte, error), error) {
	if _, err := p.lookupObject(oldKeyID); err != nil {
		return "", nil, err
	}

	// Generate new key with same parameters
	newKeyID, err := p.GenerateKey(ctx, tenantID, PurposeKEK, "AES-256")
	if err != nil {
		return "", nil, err
	}

	reencrypt := func(oldCipher []byte) ([]byte, error) {
		plain, derr := p.Decrypt(ctx, tenantID, oldKeyID, oldCipher)
		if derr != nil {
			return nil, derr
		}
		return p.Encrypt(ctx, tenantID, newKeyID, plain)
	}
	return newKeyID, reencrypt, nil
}

func (p *PKCS11Provider) DestroyKey(ctx context.Context, tenantID string, keyID string) error {
	obj, err := p.lookupObject(keyID)
	if err != nil {
		return err
	}

	session, err := p.openSession()
	if err != nil {
		return err
	}
	defer p.closeSession(session)

	if err := p.ctx.DestroyObject(session, obj); err != nil {
		return fmt.Errorf("pkcs11 destroy: %w", err)
	}

	p.handleMu.Lock()
	delete(p.handles, keyID)
	p.handleMu.Unlock()
	return nil
}

func (p *PKCS11Provider) Close() error {
	p.handleMu.Lock()
	p.handles = nil
	p.handleMu.Unlock()
	if p.ctx != nil {
		p.ctx.Finalize()
		p.ctx.Destroy()
	}
	return nil
}

func (p *PKCS11Provider) openSession() (pkcs11.SessionHandle, error) {
	session, err := p.ctx.OpenSession(p.slotID, pkcs11.CKF_RW_SESSION|pkcs11.CKF_SERIAL_SESSION)
	if err != nil {
		return 0, fmt.Errorf("pkcs11 open session: %w", err)
	}
	if p.pin != "" {
		if err := p.ctx.Login(session, pkcs11.CKU_USER, p.pin); err != nil {
			p.ctx.CloseSession(session)
			return 0, fmt.Errorf("pkcs11 login: %w", err)
		}
	}
	return session, nil
}

func (p *PKCS11Provider) closeSession(session pkcs11.SessionHandle) {
	p.ctx.Logout(session)
	p.ctx.CloseSession(session)
}

func (p *PKCS11Provider) lookupObject(keyID string) (pkcs11.ObjectHandle, error) {
	p.handleMu.RLock()
	obj, ok := p.handles[keyID]
	p.handleMu.RUnlock()
	if !ok {
		return 0, ErrKeyNotFound
	}
	return obj, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	io.ReadFull(rand.Reader, b)
	return hex.EncodeToString(b)
}
