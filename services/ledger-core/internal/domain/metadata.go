// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Metadata rules (docs/metadata-y-cobertura.md). Metadata is a flat map of
// scalar values: the HTTP adapter turns JSON numbers and booleans into their
// JSON text and rejects objects, arrays and null (ErrMetadataNotScalar), so
// everything here is already a string.
//
// No error built here ever contains a metadata value, and a key is only named
// when it does not itself look like personal data (see quoteKey).

// Metadata size limits, per map. Keys and value length are the ones the
// OpenAPI contract has always published for Metadata; now they are enforced.
const (
	MaxMetadataKeys     = 50  // keys per object
	MaxMetadataKeyLen   = 64  // bytes per key
	MaxMetadataValueLen = 500 // bytes per value
	MaxAllowlistKeys    = 64  // keys per allowlist
)

// Metadata rule violations. Each maps to its own stable 422 code.
var (
	ErrMetadataNotScalar     = errors.New("domain: metadata values must be strings, numbers or booleans")
	ErrMetadataTooLarge      = errors.New("domain: metadata exceeds the size limits")
	ErrMetadataPII           = errors.New("domain: metadata looks like personal data")
	ErrMetadataKeyNotAllowed = errors.New("domain: metadata key is not allowed in this ledger")
)

// MetadataPolicy is a ledger's allowlist of metadata keys. A nil list means
// none is configured and any key is accepted; an empty one accepts no key.
// TransactionKeys governs transactions and holds, AccountKeys accounts.
type MetadataPolicy struct {
	TransactionKeys []string `json:"transaction_keys"`
	AccountKeys     []string `json:"account_keys"`
}

// Normalize validates both allowlists and returns them sorted and without
// duplicates, so equal policies compare equal.
func (p MetadataPolicy) Normalize() (MetadataPolicy, error) {
	tx, err := normalizeKeys(p.TransactionKeys)
	if err != nil {
		return MetadataPolicy{}, fmt.Errorf("transaction_keys: %w", err)
	}
	acc, err := normalizeKeys(p.AccountKeys)
	if err != nil {
		return MetadataPolicy{}, fmt.Errorf("account_keys: %w", err)
	}
	return MetadataPolicy{TransactionKeys: tx, AccountKeys: acc}, nil
}

// Equal reports whether two normalized policies are the same. nil and empty
// lists differ: one accepts any key, the other none.
func (p MetadataPolicy) Equal(o MetadataPolicy) bool {
	return equalKeys(p.TransactionKeys, o.TransactionKeys) && equalKeys(p.AccountKeys, o.AccountKeys)
}

func equalKeys(a, b []string) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func normalizeKeys(keys []string) ([]string, error) {
	if keys == nil {
		return nil, nil
	}
	if len(keys) > MaxAllowlistKeys {
		return nil, fmt.Errorf("%w: at most %d keys", ErrMetadataTooLarge, MaxAllowlistKeys)
	}
	out := make([]string, 0, len(keys))
	seen := make(map[string]bool, len(keys))
	for _, k := range keys {
		if err := checkKey(k); err != nil {
			return nil, err
		}
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out, nil
}

// ValidateMetadata enforces what holds for every ledger: size limits and no
// obvious personal data in keys or values. Keys are checked in sorted order so
// the error is deterministic.
func ValidateMetadata(m map[string]string) error {
	if len(m) > MaxMetadataKeys {
		return fmt.Errorf("%w: at most %d keys", ErrMetadataTooLarge, MaxMetadataKeys)
	}
	for _, k := range sortedKeys(m) {
		if err := checkKey(k); err != nil {
			return err
		}
		v := m[k]
		if len(v) > MaxMetadataValueLen {
			return fmt.Errorf("%w: the value of %s exceeds %d bytes", ErrMetadataTooLarge, quoteKey(k), MaxMetadataValueLen)
		}
		if kind := DetectPII(v); kind != "" {
			return fmt.Errorf("%w: the value of %s looks like %s", ErrMetadataPII, quoteKey(k), kind)
		}
	}
	return nil
}

// CheckAllowedKeys rejects any key outside allowed. A nil allowed list means
// no allowlist is configured and every key passes.
func CheckAllowedKeys(m map[string]string, allowed []string) error {
	if allowed == nil {
		return nil
	}
	ok := make(map[string]bool, len(allowed))
	for _, k := range allowed {
		ok[k] = true
	}
	for _, k := range sortedKeys(m) {
		if !ok[k] {
			return fmt.Errorf("%w: %s", ErrMetadataKeyNotAllowed, quoteKey(k))
		}
	}
	return nil
}

func checkKey(k string) error {
	if k == "" || len(k) > MaxMetadataKeyLen {
		return fmt.Errorf("%w: keys must be 1-%d bytes", ErrMetadataTooLarge, MaxMetadataKeyLen)
	}
	if kind := DetectPII(k); kind != "" {
		return fmt.Errorf("%w: a key looks like %s", ErrMetadataPII, kind)
	}
	return nil
}

// quoteKey names a key in an error message, unless the key itself could be
// personal data or is too long to be a key at all.
func quoteKey(k string) string {
	if k == "" || len(k) > MaxMetadataKeyLen || DetectPII(k) != "" {
		return "a key"
	}
	return "key " + strconv.Quote(k)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ---- PII detectors ------------------------------------------------------------
//
// Deliberately simple: they catch the obvious leak (a raw email, card number,
// phone or IBAN pasted into metadata), not every encoding of one. Each check
// is documented in docs/metadata-y-cobertura.md together with its known false
// positives, so integrators know to prefix opaque numeric ids ("ord_...").

// PII kinds reported by DetectPII.
const (
	PIIEmail = "an email address"
	PIICard  = "a card number"
	PIIPhone = "a phone number"
	PIIIBAN  = "an IBAN"
)

var (
	emailRe = regexp.MustCompile(`(?i)[a-z0-9._%+\-]+@[a-z0-9\-]+(?:\.[a-z0-9\-]+)*\.[a-z]{2,}`)
	// A "+" followed by digits and the usual separators; 8-15 digits is the
	// E.164 range once the separators are dropped.
	phoneRe = regexp.MustCompile(`\+[0-9][0-9 .()\-]{6,24}[0-9]`)
	// A UUID is an opaque id, never personal data, but its dash-joined
	// digits can form a run that passes Luhn (…ef47-4898-8818-8331… reads
	// as 47489888188331), so UUIDs are blanked before the other checks.
	uuidRe = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
)

// DetectPII returns the kind of personal data s looks like, or "".
func DetectPII(s string) string {
	s = uuidRe.ReplaceAllString(s, " ")
	switch {
	case emailRe.MatchString(s):
		return PIIEmail
	case hasCardNumber(s):
		return PIICard
	case hasPhone(s):
		return PIIPhone
	case hasIBAN(s):
		return PIIIBAN
	}
	return ""
}

// hasCardNumber looks for a run of 13-19 digits, optionally grouped by single
// spaces or dashes ("4111 1111 1111 1111"), that starts with 2-6 (the major
// networks' ranges) and passes the Luhn check. The leading digit keeps
// millisecond timestamps (13 digits starting with 1) out. A longer run is not
// a card number, and letters around the run do not hide it.
func hasCardNumber(s string) bool {
	var digits []byte
	flush := func() bool {
		ok := len(digits) >= 13 && len(digits) <= 19 && digits[0] >= '2' && digits[0] <= '6' && luhn(digits)
		digits = digits[:0]
		return ok
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			digits = append(digits, c)
		case (c == ' ' || c == '-') && len(digits) > 0 && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9':
			// A single separator between two digits continues the run.
		default:
			if flush() {
				return true
			}
		}
	}
	return flush()
}

func luhn(digits []byte) bool {
	sum := 0
	for i := len(digits) - 1; i >= 0; i-- {
		d := int(digits[i] - '0')
		if (len(digits)-1-i)%2 == 1 {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	return sum%10 == 0
}

func hasPhone(s string) bool {
	for _, m := range phoneRe.FindAllString(s, -1) {
		n := 0
		for i := 0; i < len(m); i++ {
			if m[i] >= '0' && m[i] <= '9' {
				n++
			}
		}
		if n >= 8 && n <= 15 {
			return true
		}
	}
	return false
}

// ibanLengths is the IBAN length of each country of the SWIFT IBAN registry.
// Knowing the exact length is what keeps the mod-97 check meaningful.
var ibanLengths = map[string]int{
	"AD": 24, "AE": 23, "AL": 28, "AT": 20, "AZ": 28, "BA": 20, "BE": 16, "BG": 22,
	"BH": 22, "BR": 29, "BY": 28, "CH": 21, "CR": 22, "CY": 28, "CZ": 24, "DE": 22,
	"DK": 18, "DO": 28, "EE": 20, "EG": 29, "ES": 24, "FI": 18, "FO": 18, "FR": 27,
	"GB": 22, "GE": 22, "GI": 23, "GL": 18, "GR": 27, "GT": 28, "HR": 21, "HU": 28,
	"IE": 22, "IL": 23, "IQ": 23, "IS": 26, "IT": 27, "JO": 30, "KW": 30, "KZ": 20,
	"LB": 28, "LC": 32, "LI": 21, "LT": 20, "LU": 20, "LV": 21, "LY": 25, "MC": 27,
	"MD": 24, "ME": 22, "MK": 19, "MR": 27, "MT": 31, "MU": 30, "NL": 18, "NO": 15,
	"PK": 24, "PL": 28, "PS": 29, "PT": 25, "QA": 29, "RO": 24, "RS": 22, "SA": 24,
	"SC": 31, "SE": 24, "SI": 19, "SK": 24, "SM": 27, "ST": 25, "SV": 28, "TL": 23,
	"TN": 24, "TR": 26, "UA": 29, "VA": 22, "VG": 24, "XK": 20,
}

// hasIBAN looks, with spaces removed and letters upper-cased, for a country
// code followed by two check digits and exactly that country's IBAN length of
// letters and digits that passes the ISO 13616 mod-97 check.
func hasIBAN(s string) bool {
	u := strings.ToUpper(strings.ReplaceAll(s, " ", ""))
	for i := 0; i+4 <= len(u); i++ {
		n, ok := ibanLengths[u[i:i+2]]
		if !ok || i+n > len(u) || !isDigit(u[i+2]) || !isDigit(u[i+3]) {
			continue
		}
		if ibanChecksumOK(u[i : i+n]) {
			return true
		}
	}
	return false
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func ibanChecksumOK(iban string) bool {
	var b strings.Builder
	for _, c := range iban[4:] + iban[:4] {
		switch {
		case c >= '0' && c <= '9':
			b.WriteRune(c)
		case c >= 'A' && c <= 'Z':
			b.WriteString(strconv.Itoa(int(c-'A') + 10))
		default:
			return false
		}
	}
	n, ok := new(big.Int).SetString(b.String(), 10)
	return ok && new(big.Int).Mod(n, big.NewInt(97)).Int64() == 1
}
