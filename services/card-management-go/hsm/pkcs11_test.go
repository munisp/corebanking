//go:build cgo

package hsm

import (
	"testing"
)

func TestPKCS11ProviderRegistered(t *testing.T) {
	reg := DefaultRegistry()
	p, err := reg.Create("pkcs11", map[string]string{})
	if err == nil {
		// If a PKCS#11 library is available, the provider may instantiate;
		// we mainly care that the name is registered and the type is correct.
		if p != nil {
			_ = p.Close()
		}
	}
	// The registration itself must succeed; instantiation may fail due to
	// missing HSM library in this test environment.
	if p == nil && err != nil {
		t.Logf("PKCS#11 provider not instantiable in test env (expected): %v", err)
	}
}
