// Package hsm provides an abstraction over HSM-backed cryptographic operations
// for PCI-DSS grade key management in the card-management service.
//
// Design:
//   - All key material lives inside the HSM; PostgreSQL stores only opaque key
//     references (UUIDs) and metadata (algorithm, key type, tenant, status).
//   - Production uses a PKCS#11 provider (real HSM). Dev/test use a software
//     provider that wraps keys under an AES-256 Key Encryption Key (KEK).
//   - Every operation is tenant-scoped via x-tenant-id. If the HSM provider is
//     unavailable the service returns 503 Service Unavailable (fail-closed).
//
// Providers:
//   - PKCS11Provider  : hardware HSM via PKCS#11 (requires CGO + miekg/pkcs11).
//   - SoftwareProvider: AES-256-GCM software keystore for CI/dev.
package hsm

import (
	"context"
	"errors"
	"fmt"
)

// Common errors
var (
	ErrProviderUnavailable = errors.New("hsm provider unavailable")
	ErrKeyNotFound         = errors.New("hsm key not found")
	ErrInvalidPIN          = errors.New("invalid PIN format")
	ErrPINVerification     = errors.New("PIN verification failed")
	ErrMACVerification     = errors.New("MAC verification failed")
	ErrTenantMismatch      = errors.New("tenant mismatch")
	ErrInvalidKeyCeremony  = errors.New("invalid key ceremony state")
)

// KeyPurpose enumerates the cryptographic purposes managed by the HSM.
type KeyPurpose string

const (
	PurposePINBlock    KeyPurpose = "PIN_BLOCK"
	PurposeMAC         KeyPurpose = "MAC"
	PurposeKEK         KeyPurpose = "KEK"
	PurposeDataEncrypt KeyPurpose = "DATA_ENCRYPT"
)

// KeyMetadata is what PostgreSQL persists (never the raw key bytes).
type KeyMetadata struct {
	ID           string     `json:"id"`
	TenantID     string     `json:"tenant_id"`
	Purpose      KeyPurpose `json:"purpose"`
	Algorithm    string     `json:"algorithm"`    // e.g. "AES-256", "3DES"
	KeyType      string     `json:"key_type"`     // e.g. "ZONE", "TERMINAL"
	Status       string     `json:"status"`       // "active", "deprecated", "destroyed"
	HSMKeyHandle string     `json:"hsm_key_handle"` // opaque handle for the provider
	CreatedAt    string     `json:"created_at"`
	RotatedAt    *string    `json:"rotated_at,omitempty"`
	ParentKeyID  *string    `json:"parent_key_id,omitempty"` // for rotation chain
}

// PINBlockParams holds parameters for PIN block translation/verification.
type PINBlockParams struct {
	Format       int    // ISO 9564 format: 0 or 3
	PAN          string // clear PAN (or masked) for format 0
	EncryptedPIN []byte // encrypted PIN block
	KeyID        string // HSM key reference
}

// MACParams holds parameters for MAC generation/verification.
type MACParams struct {
	Data  []byte
	KeyID string
	MAC   []byte // for verification
}

// Provider is the HSM abstraction interface. Implementations must be safe for
// concurrent use.
type Provider interface {
	// Name returns a human-readable provider name for logging/metrics.
	Name() string

	// Health returns a non-nil error when the provider is unavailable.
	Health(ctx context.Context) error

	// GenerateKey creates a new key under the KEK and returns its opaque handle.
	// The key bytes never leave the provider boundary.
	GenerateKey(ctx context.Context, tenantID string, purpose KeyPurpose, algorithm string) (string, error)

	// Encrypt encrypts plaintext using the key referenced by keyID.
	Encrypt(ctx context.Context, tenantID string, keyID string, plaintext []byte) ([]byte, error)

	// Decrypt decrypts ciphertext using the key referenced by keyID.
	Decrypt(ctx context.Context, tenantID string, keyID string, ciphertext []byte) ([]byte, error)

	// TranslatePINBlock converts an encrypted PIN block from one encryption key
	// to another (e.g. terminal key -> zone key) without exposing the clear PIN.
	TranslatePINBlock(ctx context.Context, tenantID string, params PINBlockParams, destKeyID string) ([]byte, error)

	// VerifyPIN checks a presented PIN block against a reference value.
	VerifyPIN(ctx context.Context, tenantID string, params PINBlockParams, reference []byte) error

	// GenerateMAC produces a MAC over data using the referenced key.
	GenerateMAC(ctx context.Context, tenantID string, params MACParams) ([]byte, error)

	// VerifyMAC verifies a MAC over data using the referenced key.
	VerifyMAC(ctx context.Context, tenantID string, params MACParams) error

	// RotateKey generates a new key and re-encrypts existing data under it.
	// Returns the new key handle and a re-encryption closure that must be
	// called transactionally with the DB update.
	RotateKey(ctx context.Context, tenantID string, oldKeyID string) (newKeyID string, reencrypt func(oldCipher []byte) ([]byte, error), err error)

	// DestroyKey permanently removes a key from the HSM.
	DestroyKey(ctx context.Context, tenantID string, keyID string) error

	// Close releases provider resources.
	Close() error
}

// Registry maps provider names to constructors.
type Registry struct {
	providers map[string]func(config map[string]string) (Provider, error)
}

// NewRegistry creates an empty provider registry.
func NewRegistry() *Registry {
	return &Registry{providers: make(map[string]func(config map[string]string) (Provider, error))}
}

// Register adds a provider constructor. Panics on duplicate names.
func (r *Registry) Register(name string, ctor func(config map[string]string) (Provider, error)) {
	if _, exists := r.providers[name]; exists {
		panic(fmt.Sprintf("hsm provider %q already registered", name))
	}
	r.providers[name] = ctor
}

// Create instantiates a provider by name with the given configuration.
func (r *Registry) Create(name string, config map[string]string) (Provider, error) {
	ctor, ok := r.providers[name]
	if !ok {
		return nil, fmt.Errorf("unknown hsm provider %q", name)
	}
	return ctor(config)
}

// DefaultRegistry returns a registry pre-loaded with the built-in providers.
func DefaultRegistry() *Registry {
	r := NewRegistry()
	r.Register("software", NewSoftwareProviderFromConfig)
	// PKCS#11 is registered when CGO is available (see pkcs11.go).
	// r.Register("pkcs11", NewPKCS11ProviderFromConfig)
	return r
}
