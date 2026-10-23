// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import "testing"

func TestHolderAndProviderAccounts(t *testing.T) {
	h, err := HolderAccounts("ana", []string{"available", "incoming", "receivable"})
	if err != nil || len(h) != 4 || h[0].Path != "liabilities:holder:ana" {
		t.Fatalf("holder = %+v, %v", h, err)
	}
	if last := h[3]; last.Type != AccountAsset || last.FundClass != FundOwn {
		t.Errorf("holder receivable = %+v, want an own asset", last)
	}
	if def, _ := HolderAccounts("ana", nil); len(def) != 2 || def[1].Path != "liabilities:holder:ana:available" || def[1].AllowNegative {
		t.Errorf("default holder = %+v", def)
	}
	p, err := ProviderAccounts("Bank_X", nil)
	if err != nil || len(p) != 3 || p[0].Provider != "bank_x" || p[0].Path != "assets:provider:bank_x:custody" ||
		p[0].FundClass != FundCustomer || p[1].FundClass != FundOwn || p[2].Type != AccountLiability {
		t.Fatalf("provider = %+v, %v", p, err)
	}
	for _, bad := range []string{"", "a:b", "a/b", " a", "a b"} {
		if _, err := HolderAccounts(bad, nil); err == nil {
			t.Errorf("holder %q accepted", bad)
		}
		if _, err := ProviderAccounts(bad, nil); err == nil {
			t.Errorf("provider %q accepted", bad)
		}
	}
	if _, err := HolderAccounts("a", []string{"available", "available"}); err == nil {
		t.Error("duplicate leaf accepted")
	}
	if _, err := ProviderAccounts("a", []string{"wallet"}); err == nil {
		t.Error("unknown leaf accepted")
	}
}
