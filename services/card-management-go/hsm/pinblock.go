package hsm

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
)

// packPINBlock creates an ISO 9564 PIN block in the requested format.
// Format 0 (ANSI X9.8):  PIN length (1 nibble) + PIN (up to 12 digits) + F padding
//                         XORed with PAN (rightmost 12 digits excluding check digit).
// Format 3 (IBM 3624):   Same layout as format 0 but with random padding instead of F.
func packPINBlock(pin string, format int, pan string) ([]byte, error) {
	if format != 0 && format != 3 {
		return nil, fmt.Errorf("unsupported PIN block format %d", format)
	}
	pinLen := len(pin)
	if pinLen < 4 || pinLen > 12 {
		return nil, ErrInvalidPIN
	}
	for _, c := range pin {
		if c < '0' || c > '9' {
			return nil, ErrInvalidPIN
		}
	}

	// Build clear PIN field: length nibble + PIN digits + padding
	// ISO 9564: byte0=[len][d1], byte1=[d2][d3], byte2=[d4][d5], ...
	pinField := make([]byte, 8)
	pinField[0] = byte(pinLen<<4) | (pin[0] - '0')
	for i := 1; i < pinLen; i++ {
		idx := (i + 1) / 2
		if (i+1)%2 == 1 {
			pinField[idx] |= (pin[i] - '0')
		} else {
			pinField[idx] = (pin[i] - '0') << 4
		}
	}

	// Padding: first byte to pad is after all PIN digits.
	// PIN occupies 1 (length) + pinLen nibbles = ceil((1+pinLen)/2) bytes.
	padStart := (pinLen + 2) / 2
	if format == 0 {
		for i := padStart; i < 8; i++ {
			pinField[i] = 0xFF
		}
	} else {
		// Format 3: random padding (for software provider we use deterministic 0x0A-0x0F)
		for i := padStart; i < 8; i++ {
			pinField[i] = byte(0x0A + (i % 6))
		}
	}

	// Build PAN field from rightmost 12 digits excluding check digit
	panDigits := extractDigits(pan)
	if len(panDigits) < 13 {
		return nil, errors.New("PAN too short for PIN block")
	}
	// Rightmost 12 digits excluding check digit = positions len-13 to len-2
	pan12 := panDigits[len(panDigits)-13 : len(panDigits)-1]
	panField := make([]byte, 8)
	panField[0] = 0x00
	panField[1] = 0x00
	for i := 0; i < 12; i++ {
		idx := 2 + i/2
		if i%2 == 0 {
			panField[idx] = (pan12[i] - '0') << 4
		} else {
			panField[idx] |= (pan12[i] - '0')
		}
	}

	// XOR pinField and panField
	block := make([]byte, 8)
	for i := 0; i < 8; i++ {
		block[i] = pinField[i] ^ panField[i]
	}
	return block, nil
}

// unpackPINBlock extracts the clear PIN from an ISO 9564 PIN block.
func unpackPINBlock(block []byte, format int, pan string) (string, error) {
	if len(block) != 8 {
		return "", errors.New("PIN block must be 8 bytes")
	}
	if format != 0 && format != 3 {
		return "", fmt.Errorf("unsupported PIN block format %d", format)
	}

	panDigits := extractDigits(pan)
	if len(panDigits) < 13 {
		return "", errors.New("PAN too short for PIN block")
	}
	pan12 := panDigits[len(panDigits)-13 : len(panDigits)-1]
	panField := make([]byte, 8)
	for i := 0; i < 12; i++ {
		idx := 2 + i/2
		if i%2 == 0 {
			panField[idx] = (pan12[i] - '0') << 4
		} else {
			panField[idx] |= (pan12[i] - '0')
		}
	}

	// XOR to recover PIN field
	pinField := make([]byte, 8)
	for i := 0; i < 8; i++ {
		pinField[i] = block[i] ^ panField[i]
	}

	pinLen := int(pinField[0] >> 4)
	if pinLen < 4 || pinLen > 12 {
		return "", ErrInvalidPIN
	}

	var sb strings.Builder
	sb.WriteByte((pinField[0] & 0x0F) + '0')
	for i := 1; i < pinLen; i++ {
		idx := (i + 1) / 2
		var digit byte
		if (i+1)%2 == 1 {
			digit = pinField[idx] & 0x0F
		} else {
			digit = pinField[idx] >> 4
		}
		if digit > 9 {
			return "", ErrInvalidPIN
		}
		sb.WriteByte(digit + '0')
	}
	return sb.String(), nil
}

func extractDigits(s string) string {
	var sb strings.Builder
	for _, c := range s {
		if c >= '0' && c <= '9' {
			sb.WriteRune(c)
		}
	}
	return sb.String()
}

// FormatPINBlockForStorage encrypts a clear PIN using the HSM provider and
// returns the encrypted PIN block (what PG stores as pin_block_encrypted).
func FormatPINBlockForStorage(ctx context.Context, p Provider, tenantID, keyID, pin, pan string, format int) ([]byte, error) {
	block, err := packPINBlock(pin, format, pan)
	if err != nil {
		return nil, err
	}
	return p.Encrypt(ctx, tenantID, keyID, block)
}

// VerifyClearPIN checks a clear PIN against a stored encrypted PIN block.
// It decrypts the stored block under the HSM and compares the unpacked PIN
// in constant time. This avoids the determinism problem of comparing two
// AES-GCM ciphertexts (which use random nonces).
func VerifyClearPIN(ctx context.Context, p Provider, tenantID, keyID, pin, pan string, format int, storedEncrypted []byte) error {
	// Decrypt stored block
	storedClear, err := p.Decrypt(ctx, tenantID, keyID, storedEncrypted)
	if err != nil {
		return fmt.Errorf("verify: decrypt stored failed: %w", err)
	}
	storedPIN, err := unpackPINBlock(storedClear, format, pan)
	if err != nil {
		return fmt.Errorf("verify: unpack stored block failed: %w", err)
	}
	// Validate presented PIN format
	if len(pin) < 4 || len(pin) > 12 {
		return ErrInvalidPIN
	}
	// Constant-time comparison of PIN strings
	if len(pin) != len(storedPIN) {
		return ErrPINVerification
	}
	var v byte
	for i := 0; i < len(pin); i++ {
		v |= pin[i] ^ storedPIN[i]
	}
	if v != 0 {
		return ErrPINVerification
	}
	return nil
}

// ParseISO8583PINBlock extracts a PIN block from an ISO 8583 DE-52 field.
func ParseISO8583PINBlock(de52 []byte) ([]byte, error) {
	if len(de52) != 8 {
		return nil, errors.New("DE-52 must be 8 bytes")
	}
	return de52, nil
}

// BuildISO8583PINBlock constructs an ISO 8583 DE-52 field from a packed PIN block.
func BuildISO8583PINBlock(block []byte) ([]byte, error) {
	if len(block) != 8 {
		return nil, errors.New("PIN block must be 8 bytes")
	}
	return block, nil
}

// PINBlockHex returns a hex-encoded PIN block for logging (sensitive data
// must NOT be logged; this is for test/dev only).
func PINBlockHex(block []byte) string {
	return fmt.Sprintf("%X", block)
}

// PINLengthFromBlock returns the PIN length encoded in the first nibble of a
// clear PIN block (caller must have already decrypted).
func PINLengthFromBlock(block []byte) int {
	if len(block) == 0 {
		return 0
	}
	return int(block[0] >> 4)
}

// ValidatePINPolicy checks PIN against basic policy (length, repeating digits, sequential).
func ValidatePINPolicy(pin string) error {
	if len(pin) < 4 || len(pin) > 12 {
		return ErrInvalidPIN
	}
	if _, err := strconv.Atoi(pin); err != nil {
		return ErrInvalidPIN
	}
	// No all-same digits
	allSame := true
	for i := 1; i < len(pin); i++ {
		if pin[i] != pin[0] {
			allSame = false
			break
		}
	}
	if allSame {
		return ErrInvalidPIN
	}
	// No sequential digits (ascending or descending)
	asc := true
	desc := true
	for i := 1; i < len(pin); i++ {
		if pin[i] != pin[i-1]+1 {
			asc = false
		}
		if pin[i] != pin[i-1]-1 {
			desc = false
		}
	}
	if asc || desc {
		return ErrInvalidPIN
	}
	return nil
}

// SecureRandomPIN generates a random N-digit PIN (for tests/dev only; production
// PINs must come from the cardholder).
func SecureRandomPIN(digits int) (string, error) {
	if digits < 4 || digits > 12 {
		return "", ErrInvalidPIN
	}
	max := big.NewInt(1)
	for i := 0; i < digits; i++ {
		max.Mul(max, big.NewInt(10))
	}
	n, err := rand.Int(rand.Reader, max)
	if err != nil {
		return "", err
	}
	fmtStr := "%0" + strconv.Itoa(digits) + "d"
	return fmt.Sprintf(fmtStr, n.Int64()), nil
}

// must be here to satisfy imports
var _ = binary.BigEndian
