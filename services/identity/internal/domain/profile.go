// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

// Account kinds.
const (
	KindCompany = "company"
	KindPerson  = "person"
)

// AccountProfile is the company or person data given at signup. There is no
// KYC behind it (roadmap 7.4): it is data for the back office to read, not a
// verified identity.
type AccountProfile struct {
	Kind               string
	LegalName          string
	RegistrationNumber string // companies only; optional
	TaxID              string
	Country            string // ISO 3166-1 alpha-2, upper case
	Region             string // state / province
	City               string
	AddressLine        string
	PostalCode         string // normalized for the country
	Website            string // optional
	Phone              string // E.164
}

var (
	phonePattern  = regexp.MustCompile(`^\+[1-9][0-9]{7,14}$`)
	phoneNoise    = strings.NewReplacer(" ", "", "-", "", ".", "", "(", "", ")", "")
	postalGeneric = regexp.MustCompile(`^[A-Z0-9][A-Z0-9 -]{1,9}[A-Z0-9]$`)
	postalByCtry  = map[string]*regexp.Regexp{
		"US": regexp.MustCompile(`^[0-9]{5}(-[0-9]{4})?$`),
		"CA": regexp.MustCompile(`^[A-Z][0-9][A-Z] [0-9][A-Z][0-9]$`),
		"GB": regexp.MustCompile(`^[A-Z]{1,2}[0-9][A-Z0-9]? [0-9][A-Z]{2}$`),
		"CL": regexp.MustCompile(`^[0-9]{7}$`),
		"MX": regexp.MustCompile(`^[0-9]{5}$`),
		"CO": regexp.MustCompile(`^[0-9]{6}$`),
		"PE": regexp.MustCompile(`^[0-9]{5}$`),
		"ES": regexp.MustCompile(`^[0-9]{5}$`),
		"DE": regexp.MustCompile(`^[0-9]{5}$`),
		"FR": regexp.MustCompile(`^[0-9]{5}$`),
		"BR": regexp.MustCompile(`^[0-9]{5}-[0-9]{3}$`),
		"AR": regexp.MustCompile(`^([0-9]{4}|[A-Z][0-9]{4}[A-Z]{3})$`),
	}
)

// Countries is the ISO 3166-1 alpha-2 set the signup accepts.
var countries = func() map[string]bool {
	m := map[string]bool{}
	for _, c := range strings.Fields(`AD AE AF AG AI AL AM AO AQ AR AS AT AU AW AX AZ BA BB BD BE BF BG BH BI BJ BL BM BN BO
BQ BR BS BT BV BW BY BZ CA CC CD CF CG CH CI CK CL CM CN CO CR CU CV CW CX CY CZ DE DJ DK DM DO DZ EC EE EG EH ER ES ET FI
FJ FK FM FO FR GA GB GD GE GF GG GH GI GL GM GN GP GQ GR GS GT GU GW GY HK HM HN HR HT HU ID IE IL IM IN IO IQ IR IS IT JE
JM JO JP KE KG KH KI KM KN KP KR KW KY KZ LA LB LC LI LK LR LS LT LU LV LY MA MC MD ME MF MG MH MK ML MM MN MO MP MQ MR MS
MT MU MV MW MX MY MZ NA NC NE NF NG NI NL NO NP NR NU NZ OM PA PE PF PG PH PK PL PM PN PR PS PT PW PY QA RE RO RS RU RW SA
SB SC SD SE SG SH SI SJ SK SL SM SN SO SR SS ST SV SX SY SZ TC TD TF TG TH TJ TK TL TM TN TO TR TT TV TW TZ UA UG UM US UY
UZ VA VC VE VG VI VN VU WF WS YE YT ZA ZM ZW`) {
		m[c] = true
	}
	return m
}()

// ValidCountry reports whether c is an ISO 3166-1 alpha-2 code (upper case).
func ValidCountry(c string) bool { return countries[c] }

// ProfileError names the offending field so a form can point at it.
type ProfileError struct{ Field, Msg string }

func (e ProfileError) Error() string { return e.Field + ": " + e.Msg }

func text(field, raw string, min, max int) (string, error) {
	v := strings.Join(strings.Fields(raw), " ") // trim and collapse whitespace
	if len([]rune(v)) < min {
		return "", ProfileError{field, "is required"}
	}
	if len([]rune(v)) > max {
		return "", ProfileError{field, fmt.Sprintf("must be at most %d characters", max)}
	}
	for _, r := range v {
		if unicode.IsControl(r) {
			return "", ProfileError{field, "contains control characters"}
		}
	}
	return v, nil
}

// NormalizePhone strips separators and checks E.164 ("+" and 8–15 digits).
func NormalizePhone(raw string) (string, bool) {
	p := phoneNoise.Replace(strings.TrimSpace(raw))
	return p, phonePattern.MatchString(p)
}

// NormalizePostalCode upper-cases, collapses spaces and checks the shape the
// country uses; countries without a specific rule get a generic 3–11 character
// check. Canadian and British codes are returned with their single space.
func NormalizePostalCode(country, raw string) (string, bool) {
	p := strings.ToUpper(strings.Join(strings.Fields(raw), " "))
	switch country {
	case "CA", "GB":
		compact := strings.ReplaceAll(p, " ", "")
		if len(compact) > 3 {
			p = compact[:len(compact)-3] + " " + compact[len(compact)-3:]
		}
	case "BR":
		if c := strings.ReplaceAll(p, "-", ""); len(c) == 8 {
			p = c[:5] + "-" + c[5:]
		}
	}
	if re, ok := postalByCtry[country]; ok {
		return p, re.MatchString(p)
	}
	return p, postalGeneric.MatchString(p)
}

// Normalize trims and validates every field, returning the cleaned profile or
// the first ProfileError. Server-side only: the console's checks are advice.
func (p AccountProfile) Normalize() (AccountProfile, error) {
	var out AccountProfile
	var err error
	switch p.Kind {
	case KindCompany, KindPerson:
		out.Kind = p.Kind
	default:
		return out, ProfileError{"kind", "must be company or person"}
	}
	if out.LegalName, err = text("legal_name", p.LegalName, 2, 255); err != nil {
		return out, err
	}
	if out.RegistrationNumber, err = text("registration_number", p.RegistrationNumber, 0, 64); err != nil {
		return out, err
	}
	if out.Kind == KindPerson && out.RegistrationNumber != "" {
		return out, ProfileError{"registration_number", "applies to companies only"}
	}
	if out.TaxID, err = text("tax_id", p.TaxID, 3, 64); err != nil {
		return out, err
	}
	out.Country = strings.ToUpper(strings.TrimSpace(p.Country))
	if !ValidCountry(out.Country) {
		return out, ProfileError{"country", "must be an ISO 3166-1 alpha-2 code such as CL or US"}
	}
	if out.Region, err = text("region", p.Region, 1, 100); err != nil {
		return out, err
	}
	if out.City, err = text("city", p.City, 1, 100); err != nil {
		return out, err
	}
	if out.AddressLine, err = text("address_line", p.AddressLine, 3, 255); err != nil {
		return out, err
	}
	pc, ok := NormalizePostalCode(out.Country, p.PostalCode)
	if !ok {
		return out, ProfileError{"postal_code", "is not a valid postal code for " + out.Country}
	}
	out.PostalCode = pc
	if site := strings.TrimSpace(p.Website); site != "" {
		u, perr := url.Parse(site)
		if perr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || len(site) > 255 {
			return out, ProfileError{"website", "must be an http(s) address of at most 255 characters"}
		}
		out.Website = site
	}
	if out.Phone, ok = NormalizePhone(p.Phone); !ok {
		return out, ProfileError{"phone", "must be an international number such as +56912345678"}
	}
	return out, nil
}
