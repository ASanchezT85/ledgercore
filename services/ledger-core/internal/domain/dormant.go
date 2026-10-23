// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import "strings"

// HolderDormant is the leaf that receives what a holder still had when the
// operator closed it (ADR-020 §7): the holder's own customer liability, frozen,
// so the money stays the holder's and stays claimable. It is not an onboarding
// leaf: only a sweep creates it.
const HolderDormant = "dormant"

// IsHolderRoot reports whether path is a holder's parent account
// (liabilities:holder:<h>), the account a sweep is called on.
func IsHolderRoot(path string) bool {
	segs := strings.Split(path, ":")
	return len(segs) == 3 && segs[0] == "liabilities" && segs[1] == "holder" && segs[2] != ""
}

// DormantPath is the dormant leaf of the holder whose parent is root.
func DormantPath(root string) string { return root + ":" + HolderDormant }
