//go:build !cgo

package hsm

import (
	"testing"
)

func TestPKCS11ProviderSkippedWithoutCGO(t *testing.T) {
	t.Skip("CGO not enabled — PKCS#11 provider unavailable")
}
