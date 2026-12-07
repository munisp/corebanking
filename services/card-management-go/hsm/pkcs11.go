//go:build !cgo

package hsm

// pkcs11.go documents the PKCS#11 provider interface for production HSMs.
//
// Because miekg/pkcs11 requires CGO (links against libpkcs11), this file
// provides the design contract and a stub constructor. The actual
// implementation should live in pkcs11_cgo.go (build-tagged +build cgo)
// and be compiled with:
//
//   CGO_ENABLED=1 go build -tags cgo ./...
//
// Required environment variables:
//   HSM_PKCS11_LIBRARY   - path to PKCS#11 shared library (e.g. /usr/lib/softhsm/libsofthsm2.so)
//   HSM_PKCS11_SLOT      - slot label or index
//   HSM_PKCS11_PIN       - HSM PIN / SO password
//   HSM_PKCS11_KEY_LABEL - prefix for generated key labels
//
// Operations mapped to PKCS#11 mechanisms:
//   GenerateKey         -> C_GenerateKey (CKM_AES_KEY_GEN, CKM_DES3_KEY_GEN)
//   Encrypt/Decrypt     -> C_EncryptInit/C_Encrypt (CKM_AES_GCM, CKM_DES3_CBC)
//   TranslatePINBlock   -> C_Decrypt (source) + C_Encrypt (dest) inside HSM session
//   VerifyPIN           -> C_Decrypt + constant-time comparison (or vendor-specific verify)
//   GenerateMAC         -> C_Sign (CKM_AES_CMAC, CKM_SHA256_HMAC)
//   VerifyMAC           -> C_Verify
//   RotateKey           -> C_WrapKey (old) + C_UnwrapKey (new) + C_DestroyObject (old)
//   DestroyKey          -> C_DestroyObject
//
// The PKCS11Provider MUST keep all key objects with CKA_SENSITIVE=TRUE and
// CKA_EXTRACTABLE=FALSE so that key bytes never leave the HSM.

import (
	"fmt"
)

// NewPKCS11ProviderFromConfig is a stub that returns an error when CGO is
// disabled. The real implementation lives in pkcs11_cgo.go.
func NewPKCS11ProviderFromConfig(cfg map[string]string) (Provider, error) {
	_ = cfg
	return nil, fmt.Errorf("PKCS#11 provider requires CGO_ENABLED=1 and libpkcs11; " +
		"set HSM_PROVIDER=software for dev/test or compile with -tags cgo")
}
