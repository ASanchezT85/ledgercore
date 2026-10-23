// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package main

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/go-webauthn/webauthn/webauthn"
)

// newWebAuthn builds the passkey relying party. Unset, the RP ID is the host of
// the console URL and the only allowed origin is the console's own origin: a
// passkey is bound to the site the browser shows, so these must match what
// users type in the address bar, not where identity listens.
func newWebAuthn(consoleURL, rpID, origins string) (*webauthn.WebAuthn, error) {
	u, err := url.Parse(consoleURL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("LEDGERCORE_CONSOLE_URL %q is not a valid URL", consoleURL)
	}
	if rpID == "" {
		rpID = u.Hostname()
	}
	var list []string
	for _, o := range strings.Split(origins, ",") {
		if o = strings.TrimSpace(o); o != "" {
			list = append(list, strings.TrimRight(o, "/"))
		}
	}
	if len(list) == 0 {
		list = []string{u.Scheme + "://" + u.Host}
	}
	return webauthn.New(&webauthn.Config{RPID: rpID, RPDisplayName: "LedgerCore", RPOrigins: list})
}
