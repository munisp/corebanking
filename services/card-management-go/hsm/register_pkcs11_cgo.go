//go:build cgo

package hsm

func registerPKCS11(r *Registry) {
	r.Register("pkcs11", NewPKCS11ProviderFromConfig)
}
