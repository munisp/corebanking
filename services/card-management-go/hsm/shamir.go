package hsm

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
)

// ShamirShare represents a single share in a Shamir Secret Sharing scheme over GF(256).
type ShamirShare struct {
	Index byte  // x-coordinate (non-zero)
	Value []byte // y-coordinate (same length as secret)
}

// shamirSplit splits secret into N shares where any M can reconstruct.
// Uses GF(2^8) with irreducible polynomial 0x11b.
func shamirSplit(secret []byte, n, m int) ([]ShamirShare, error) {
	if n < 2 || m < 2 || m > n {
		return nil, fmt.Errorf("invalid parameters: need n>=2, 2<=m<=n, got n=%d m=%d", n, m)
	}
	if len(secret) == 0 {
		return nil, fmt.Errorf("secret cannot be empty")
	}

	shares := make([]ShamirShare, n)
	for i := range shares {
		shares[i] = ShamirShare{Index: byte(i + 1), Value: make([]byte, len(secret))}
	}

	// For each byte position, create a random degree-(m-1) polynomial
	// where the constant term is the secret byte.
	for pos := 0; pos < len(secret); pos++ {
		coeffs := make([]byte, m)
		coeffs[0] = secret[pos]
		// Random coefficients for x^1 .. x^(m-1)
		if _, err := io.ReadFull(rand.Reader, coeffs[1:]); err != nil {
			return nil, fmt.Errorf("shamir: random read failed: %w", err)
		}

		for i := 0; i < n; i++ {
			x := byte(i + 1)
			shares[i].Value[pos] = polyEval(coeffs, x)
		}
	}

	return shares, nil
}

// shamirReconstruct recovers the secret from at least M shares using Lagrange interpolation.
func shamirReconstruct(shares []ShamirShare) ([]byte, error) {
	if len(shares) == 0 {
		return nil, fmt.Errorf("no shares provided")
	}
	secretLen := len(shares[0].Value)
	if secretLen == 0 {
		return nil, fmt.Errorf("empty share values")
	}
	for i, sh := range shares {
		if len(sh.Value) != secretLen {
			return nil, fmt.Errorf("share %d has wrong length", i)
		}
		if sh.Index == 0 {
			return nil, fmt.Errorf("share %d has invalid index 0", i)
		}
	}

	secret := make([]byte, secretLen)
	for pos := 0; pos < secretLen; pos++ {
		secret[pos] = lagrangeInterpolateAtZero(shares, pos)
	}
	return secret, nil
}

// polyEval evaluates a polynomial at x in GF(256).
func polyEval(coeffs []byte, x byte) byte {
	var result byte
	for i := len(coeffs) - 1; i >= 0; i-- {
		result = gfMul(result, x) ^ coeffs[i]
	}
	return result
}

// lagrangeInterpolateAtZero computes f(0) for the unique polynomial passing through the shares.
func lagrangeInterpolateAtZero(shares []ShamirShare, pos int) byte {
	var secret byte
	for i, si := range shares {
		var numerator, denominator byte = 1, 1
		for j, sj := range shares {
			if i == j {
				continue
			}
			numerator = gfMul(numerator, sj.Index)
			denominator = gfMul(denominator, si.Index^sj.Index)
		}
		secret ^= gfMul(si.Value[pos], gfDiv(numerator, denominator))
	}
	return secret
}

// gfAdd is XOR in GF(256).
func gfAdd(a, b byte) byte { return a ^ b }

// gfMul multiplies two bytes in GF(2^8) with irreducible polynomial 0x11b.
func gfMul(a, b byte) byte {
	var p byte
	for i := 0; i < 8; i++ {
		if b&1 != 0 {
			p ^= a
		}
		carry := a & 0x80
		a <<= 1
		if carry != 0 {
			a ^= 0x1b // x^8 + x^4 + x^3 + x + 1 => 0x11b, but we use 0x1b after shift
		}
		b >>= 1
	}
	return p
}

// gfDiv divides a by b in GF(256) using the multiplicative inverse.
func gfDiv(a, b byte) byte {
	if b == 0 {
		return 0
	}
	return gfMul(a, gfInv(b))
}

// gfInv computes the multiplicative inverse using exponentiation.
// In GF(2^8), a^(-1) = a^254 since a^255 = 1 for a != 0.
func gfInv(a byte) byte {
	if a == 0 {
		return 0
	}
	var result byte = 1
	b := a
	for i := 0; i < 7; i++ { // a^254 = a^(128+64+32+16+8+4+2)
		b = gfMul(b, b) // square
		result = gfMul(result, b)
	}
	return result
}

// shareToComponent converts a ShamirShare to a CustodianComponent with checksum.
func shareToComponent(idx int, share ShamirShare) CustodianComponent {
	// Value is the share bytes; Index is prepended for transport
	data := append([]byte{share.Index}, share.Value...)
	chk := sha256.Sum256(data)
	return CustodianComponent{
		CustodianID: fmt.Sprintf("custodian-%03d", idx+1),
		ShareHex:    hex.EncodeToString(data),
		Checksum:    hex.EncodeToString(chk[:]),
	}
}

// componentToShare converts a CustodianComponent back to a ShamirShare.
func componentToShare(c CustodianComponent) (ShamirShare, error) {
	data, err := hex.DecodeString(c.ShareHex)
	if err != nil {
		return ShamirShare{}, fmt.Errorf("invalid share hex: %w", err)
	}
	if len(data) < 2 {
		return ShamirShare{}, fmt.Errorf("share too short")
	}
	chk := sha256.Sum256(data)
	if hex.EncodeToString(chk[:]) != c.Checksum {
		return ShamirShare{}, fmt.Errorf("checksum mismatch for %s", c.CustodianID)
	}
	return ShamirShare{Index: data[0], Value: data[1:]}, nil
}
