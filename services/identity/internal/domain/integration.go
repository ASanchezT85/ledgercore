// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import "strings"

// IntegrationKey is one value an integration needs. Required keys decide
// whether the integration is ready; optional ones (an SMTP relay without
// authentication) never do.
type IntegrationKey struct {
	Name     string
	Required bool
}

// IntegrationContract is the set of keys one integration asks for (roadmap 7.9).
type IntegrationContract struct {
	Provider string
	Keys     []IntegrationKey
}

// IntegrationContracts are LedgerCore's own integrations. Adding a provider is
// adding an entry here; the store, the resolver and the API need no change.
var IntegrationContracts = []IntegrationContract{
	{Provider: "smtp", Keys: []IntegrationKey{
		{"host", true}, {"port", true}, {"from", true}, {"username", false}, {"password", false}}},
	{Provider: "sms", Keys: []IntegrationKey{
		{"account_sid", true}, {"auth_token", true}, {"from_number", true}}},
	{Provider: "ipinfo", Keys: []IntegrationKey{{"token", true}}},
}

// FindIntegrationContract returns the contract of a provider.
func FindIntegrationContract(provider string) (IntegrationContract, bool) {
	for _, c := range IntegrationContracts {
		if c.Provider == provider {
			return c, true
		}
	}
	return IntegrationContract{}, false
}

// HasKey reports whether name is one of the contract's keys.
func (c IntegrationContract) HasKey(name string) bool {
	for _, k := range c.Keys {
		if k.Name == name {
			return true
		}
	}
	return false
}

// IntegrationEnvVar is the environment variable that still supplies a key when
// the database has none: LEDGERCORE_<PROVIDER>_<NAME> (LEDGERCORE_SMTP_HOST).
func IntegrationEnvVar(provider, name string) string {
	return "LEDGERCORE_" + strings.ToUpper(provider) + "_" + strings.ToUpper(name)
}
