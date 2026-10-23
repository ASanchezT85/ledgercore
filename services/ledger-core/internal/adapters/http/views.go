// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package httpapi

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/money"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// Wire representations following contracts/openapi/ledger.v1.yaml: amounts
// are string-encoded int64 minor units and normal_balance uses DEBIT/CREDIT.

type moneyView struct {
	Asset  string `json:"asset"`
	Amount string `json:"amount"`
}

func newMoneyView(a money.Amount) moneyView {
	return moneyView{Asset: a.Asset, Amount: strconv.FormatInt(a.Units, 10)}
}

// moneyBody is the request shape of a monetary amount.
type moneyBody struct {
	Asset  string `json:"asset"`
	Amount string `json:"amount"`
}

func (m moneyBody) toAmount() (money.Amount, error) {
	units, err := strconv.ParseInt(strings.TrimSpace(m.Amount), 10, 64)
	if err != nil {
		return money.Amount{}, err
	}
	return money.Amount{Asset: m.Asset, Units: units}, nil
}

// metadataBody is the request shape of metadata: a flat object whose values
// are strings, numbers or booleans. Numbers and booleans are stored as their
// JSON text (10.50 -> "10.50", true -> "true"); metadata is a map of strings
// everywhere past this point, the hash chain's canonical form included.
type metadataBody map[string]json.RawMessage

func (m metadataBody) toMap() (map[string]string, error) {
	if m == nil {
		return nil, nil
	}
	out := make(map[string]string, len(m))
	for k, raw := range m {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			return nil, domain.ErrMetadataNotScalar
		}
		switch x := v.(type) {
		case string:
			out[k] = x
		case json.Number:
			out[k] = x.String()
		case bool:
			out[k] = strconv.FormatBool(x)
		default: // object, array or null; the key is not named, it could be PII
			return nil, domain.ErrMetadataNotScalar
		}
	}
	return out, nil
}

func normalBalanceOut(nb domain.NormalBalance) string {
	if nb == domain.NormalDebit {
		return string(domain.DirectionDebit)
	}
	return string(domain.DirectionCredit)
}

func normalBalanceIn(s string) (domain.NormalBalance, bool) {
	switch strings.ToUpper(s) {
	case string(domain.DirectionDebit):
		return domain.NormalDebit, true
	case string(domain.DirectionCredit):
		return domain.NormalCredit, true
	}
	return "", false
}

type ledgerView struct {
	ID          uuid.UUID         `json:"id"`
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Environment string            `json:"environment"`
	Metadata    map[string]string `json:"metadata"`
	// MetadataPolicy lists are null when no allowlist is configured.
	MetadataPolicy domain.MetadataPolicy `json:"metadata_policy"`
	RequireFXQuote bool                  `json:"require_fx_quote"`
	// AutoApproveReconciliation: the reconciliation rule approves the
	// adjustment requests it covers (6.20).
	AutoApproveReconciliation bool `json:"auto_approve_reconciliation"`
	// LossAllocation is null until the tenant configures it: there is no default.
	LossAllocation *domain.LossAllocation `json:"loss_allocation"`
	// StaleMovementAfter is null while the stale check is off (ADR-019 §8).
	StaleMovementAfter *string `json:"stale_movement_after"`
	// StepUpThresholds is {} while step-up is off (ADR-030).
	StepUpThresholds domain.StepUpThresholds `json:"step_up_thresholds"`
	CreatedAt        time.Time               `json:"created_at"`
}

// durationText renders d without trailing zero units: 720h, 1h30m, 90s -> 1m30s.
func durationText(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = s[:len(s)-2]
	}
	if strings.HasSuffix(s, "h0m") {
		s = s[:len(s)-2]
	}
	return s
}

func newLedgerView(l domain.Ledger) ledgerView {
	var loss *domain.LossAllocation
	if l.LossAllocation != "" {
		loss = &l.LossAllocation
	}
	stepUp := l.StepUpThresholds
	if stepUp == nil {
		stepUp = domain.StepUpThresholds{}
	}
	var stale *string
	if l.StaleMovementAfter > 0 {
		s := durationText(l.StaleMovementAfter)
		stale = &s
	}
	return ledgerView{
		StaleMovementAfter:        stale,
		LossAllocation:            loss,
		ID:                        l.ID,
		Name:                      l.Name,
		Description:               l.Description,
		Environment:               l.Environment,
		Metadata:                  orEmpty(l.Metadata),
		MetadataPolicy:            l.MetadataPolicy,
		RequireFXQuote:            l.RequireFXQuote,
		StepUpThresholds:          stepUp,
		CreatedAt:                 l.CreatedAt,
		AutoApproveReconciliation: l.AutoApproveReconciliation,
	}
}

type coverageRowView struct {
	Asset       string `json:"asset"`
	Exponent    int    `json:"exponent"`
	Assets      string `json:"customer_assets"`
	Liabilities string `json:"customer_liabilities"`
	Receivables string `json:"customer_receivables"`
	Negative    int64  `json:"negative_accounts"`
	Claims      string `json:"customer_claims"`
	Covered     bool   `json:"covered"`
	Shortfall   string `json:"shortfall"`
}

type coverageView struct {
	LedgerID uuid.UUID         `json:"ledger_id"`
	AsOf     *time.Time        `json:"as_of,omitempty"` // set when the report was asked for a date
	Covered  bool              `json:"covered"`         // every asset covered
	Data     []coverageRowView `json:"data"`
}

func newCoverageView(ledgerID uuid.UUID, rows []domain.CoverageRow) coverageView {
	v := coverageView{LedgerID: ledgerID, Covered: true, Data: make([]coverageRowView, len(rows))}
	for i, r := range rows {
		v.Data[i] = coverageRowView{
			Asset:       r.Asset,
			Exponent:    domain.AssetExponent(r.Asset),
			Assets:      strconv.FormatInt(r.Assets, 10),
			Liabilities: strconv.FormatInt(r.Liabilities, 10),
			Receivables: strconv.FormatInt(r.Receivables, 10),
			Negative:    r.NegativeAccounts,
			Claims:      strconv.FormatInt(r.Claims, 10),
			Covered:     r.Covered(),
			Shortfall:   strconv.FormatInt(r.Shortfall(), 10),
		}
		v.Covered = v.Covered && r.Covered()
	}
	return v
}

type fxValueView struct {
	ConversionNet       string     `json:"conversion_net"`
	CustomerAssets      string     `json:"customer_assets"`
	CustomerLiabilities string     `json:"customer_liabilities"`
	QuoteID             *uuid.UUID `json:"quote_id,omitempty"` // absent for the reporting asset
}

type fxPositionRowView struct {
	Asset               string       `json:"asset"`
	Exponent            int          `json:"exponent"`
	ConversionNet       string       `json:"conversion_net"`
	CustomerAssets      string       `json:"customer_assets"`
	CustomerLiabilities string       `json:"customer_liabilities"`
	Value               *fxValueView `json:"value,omitempty"`
}

type fxPositionView struct {
	LedgerID       uuid.UUID           `json:"ledger_id"`
	ReportingAsset string              `json:"reporting_asset,omitempty"`
	Data           []fxPositionRowView `json:"data"`
	Total          *fxValueView        `json:"total,omitempty"`
	Unvalued       []string            `json:"unvalued,omitempty"`
	Quotes         []fxQuoteView       `json:"quotes,omitempty"`
}

func newFXValueView(v *domain.FXValue) *fxValueView {
	if v == nil {
		return nil
	}
	return &fxValueView{
		ConversionNet:       strconv.FormatInt(v.ConversionNet, 10),
		CustomerAssets:      strconv.FormatInt(v.CustomerAssets, 10),
		CustomerLiabilities: strconv.FormatInt(v.CustomerLiabilities, 10),
		QuoteID:             v.QuoteID,
	}
}

func newFXPositionView(rep domain.FXPositionReport) fxPositionView {
	v := fxPositionView{
		LedgerID: rep.LedgerID, ReportingAsset: rep.ReportingAsset, Unvalued: rep.Unvalued,
		Data: make([]fxPositionRowView, len(rep.Rows)), Total: newFXValueView(rep.Total),
	}
	for i, r := range rep.Rows {
		v.Data[i] = fxPositionRowView{
			Asset: r.Asset, Exponent: domain.AssetExponent(r.Asset),
			ConversionNet:       strconv.FormatInt(r.ConversionNet, 10),
			CustomerAssets:      strconv.FormatInt(r.CustomerAssets, 10),
			CustomerLiabilities: strconv.FormatInt(r.CustomerLiabilities, 10),
			Value:               newFXValueView(r.Value),
		}
	}
	for _, q := range rep.Quotes {
		v.Quotes = append(v.Quotes, newFXQuoteView(q))
	}
	return v
}

// coverageSnapshotView is a stored coverage report: the same rows /coverage
// returns plus the snapshot's identity and hash (sha256 of the canonical
// report, hex).
type coverageSnapshotView struct {
	ID           uuid.UUID         `json:"id"`
	LedgerID     uuid.UUID         `json:"ledger_id"`
	AsOf         time.Time         `json:"as_of"`
	TakenAt      time.Time         `json:"taken_at"`
	TakenBy      string            `json:"taken_by"`
	SnapshotHash string            `json:"snapshot_hash"`
	Covered      bool              `json:"covered"`
	Data         []coverageRowView `json:"data"`
}

func newCoverageSnapshotView(s domain.CoverageSnapshot) (coverageSnapshotView, error) {
	rows, err := s.Rows()
	if err != nil {
		return coverageSnapshotView{}, err
	}
	c := newCoverageView(s.LedgerID, rows)
	return coverageSnapshotView{ID: s.ID, LedgerID: s.LedgerID, AsOf: s.AsOf, TakenAt: s.TakenAt, TakenBy: s.TakenBy,
		SnapshotHash: hex.EncodeToString(s.Hash), Covered: c.Covered, Data: c.Data}, nil
}

type accountView struct {
	ID            uuid.UUID         `json:"id"`
	LedgerID      uuid.UUID         `json:"ledger_id"`
	Name          string            `json:"name"`
	Type          string            `json:"type"`
	NormalBalance string            `json:"normal_balance"`
	Status        string            `json:"status"`
	AllowNegative bool              `json:"allow_negative"`
	FundClass     string            `json:"fund_class"`
	Liquidity     string            `json:"liquidity"`
	Transit       bool              `json:"transit"`
	Suspense      bool              `json:"suspense"`
	Provider      string            `json:"provider,omitempty"`
	ClaimProvider string            `json:"claim_provider,omitempty"`
	Postable      bool              `json:"postable"`
	Metadata      map[string]string `json:"metadata"`
	CreatedAt     time.Time         `json:"created_at"`
	// The freeze in force (6.17); absent unless the account is frozen.
	FreezeMode    string `json:"freeze_mode,omitempty"`
	FreezeReason  string `json:"freeze_reason,omitempty"`
	FreezeCaseRef string `json:"freeze_case_ref,omitempty"`
}

func newAccountView(a domain.Account) accountView {
	return accountView{
		FreezeMode:    string(a.FreezeMode),
		FreezeReason:  a.FreezeReason,
		FreezeCaseRef: a.FreezeCaseRef,
		ID:            a.ID,
		LedgerID:      a.LedgerID,
		Name:          a.Name,
		Type:          string(a.Type),
		NormalBalance: normalBalanceOut(a.NormalBalance),
		Status:        a.Status,
		AllowNegative: a.AllowNegative,
		FundClass:     string(a.FundClass),
		Liquidity:     string(a.Liquidity),
		Transit:       a.Transit,
		Suspense:      a.Suspense,
		Provider:      a.Provider,
		ClaimProvider: a.ClaimProvider,
		Postable:      a.Postable,
		Metadata:      orEmpty(a.Metadata),
		CreatedAt:     a.CreatedAt,
	}
}

type balanceView struct {
	Asset     string `json:"asset"`
	Exponent  int    `json:"exponent"`
	Posted    string `json:"posted"`
	Pending   string `json:"pending"`
	Available string `json:"available"`
	Held      string `json:"held"`
	Debits    string `json:"posted_debits"`
	Credits   string `json:"posted_credits"`
	Version   int64  `json:"version"`
}

func newBalanceView(b domain.Balance, nb domain.NormalBalance) balanceView {
	return balanceView{
		Asset:     b.Asset,
		Exponent:  domain.AssetExponent(b.Asset),
		Posted:    strconv.FormatInt(b.PostedNet(nb), 10),
		Pending:   strconv.FormatInt(b.PendingNet(nb), 10),
		Available: strconv.FormatInt(b.Available(nb), 10),
		Held:      strconv.FormatInt(b.Held, 10),
		Debits:    strconv.FormatInt(b.PostedDebits, 10),
		Credits:   strconv.FormatInt(b.PostedCredits, 10),
		Version:   b.Version,
	}
}

type postingView struct {
	ID        uuid.UUID `json:"id"`
	AccountID uuid.UUID `json:"account_id"`
	Direction string    `json:"direction"`
	Amount    moneyView `json:"amount"`
}

type transactionView struct {
	ID             uuid.UUID           `json:"id"`
	LedgerID       uuid.UUID           `json:"ledger_id"`
	IdempotencyKey string              `json:"idempotency_key"`
	Reference      string              `json:"reference,omitempty"`
	Description    string              `json:"description,omitempty"`
	Status         string              `json:"status"`
	Postings       []postingView       `json:"postings"`
	Metadata       map[string]string   `json:"metadata"`
	ReversedBy     *uuid.UUID          `json:"reversed_by"`
	Reverses       *uuid.UUID          `json:"reverses"`
	AdjustsPeriod  *uuid.UUID          `json:"adjusts_period_id"`
	PostingGroup   *uuid.UUID          `json:"posting_group_id"`
	PostingRule    *uuid.UUID          `json:"posting_rule_id"`
	Transfer       *uuid.UUID          `json:"transfer_id"`
	Movement       *domain.MovementRef `json:"movement"`
	Reversal       *reversalView       `json:"reversal,omitempty"`
	EffectiveAt    time.Time           `json:"effective_at"`
	CreatedAt      time.Time           `json:"created_at"`
	PostedAt       *time.Time          `json:"posted_at"`
}

// reversalView is the effective reversal state of a transaction (6.12), read
// only by GET /v1/transactions/{id}. reversed_amount is set for a single-asset
// transaction.
type reversalView struct {
	EffectiveStatus string     `json:"effective_status"`
	ReversedAmount  *moneyView `json:"reversed_amount,omitempty"`
}

func newReversalView(t domain.Transaction) *reversalView {
	if t.Reversal == nil {
		return nil
	}
	v := &reversalView{EffectiveStatus: string(t.Reversal.EffectiveStatus)}
	if asset, _, single := domain.PostingTotal(t); single {
		m := newMoneyView(money.Amount{Asset: asset, Units: t.Reversal.ReversedUnits})
		v.ReversedAmount = &m
	}
	return v
}

func newTransactionView(t domain.Transaction) transactionView {
	postings := make([]postingView, len(t.Postings))
	for i, p := range t.Postings {
		postings[i] = postingView{
			ID:        p.ID,
			AccountID: p.AccountID,
			Direction: string(p.Direction),
			Amount:    newMoneyView(p.Amount),
		}
	}
	return transactionView{
		ID:             t.ID,
		LedgerID:       t.LedgerID,
		IdempotencyKey: t.IdempotencyKey,
		Reference:      t.Reference,
		Description:    t.Description,
		Status:         string(t.Status),
		Postings:       postings,
		Metadata:       orEmpty(t.Metadata),
		ReversedBy:     t.ReversedByID,
		Reverses:       t.ReversesID,
		AdjustsPeriod:  t.AdjustsPeriodID,
		PostingGroup:   t.PostingGroupID,
		PostingRule:    t.PostingRuleID,
		Transfer:       t.TransferID,
		Movement:       t.Movement,
		Reversal:       newReversalView(t),
		EffectiveAt:    t.EffectiveAt,
		CreatedAt:      t.CreatedAt,
		PostedAt:       t.PostedAt,
	}
}

type entryView struct {
	ID            uuid.UUID `json:"id"`
	TransactionID uuid.UUID `json:"transaction_id"`
	AccountID     uuid.UUID `json:"account_id"`
	Direction     string    `json:"direction"`
	Amount        moneyView `json:"amount"`
	CreatedAt     time.Time `json:"created_at"`
}

func newEntryView(e domain.Entry) entryView {
	return entryView{
		ID:            e.ID,
		TransactionID: e.TransactionID,
		AccountID:     e.AccountID,
		Direction:     string(e.Direction),
		Amount:        newMoneyView(e.Amount),
		CreatedAt:     e.CreatedAt,
	}
}

type holdView struct {
	ID             uuid.UUID           `json:"id"`
	LedgerID       uuid.UUID           `json:"ledger_id"`
	AccountID      uuid.UUID           `json:"account_id"`
	IdempotencyKey string              `json:"idempotency_key"`
	Amount         moneyView           `json:"amount"`
	Status         string              `json:"status"`
	TransactionID  *uuid.UUID          `json:"transaction_id"`
	Movement       *domain.MovementRef `json:"movement"`
	ExpiresAt      time.Time           `json:"expires_at"`
	Metadata       map[string]string   `json:"metadata"`
	CreatedAt      time.Time           `json:"created_at"`
}

func newHoldView(h domain.Hold) holdView {
	return holdView{
		ID:             h.ID,
		LedgerID:       h.LedgerID,
		AccountID:      h.AccountID,
		IdempotencyKey: h.IdempotencyKey,
		Amount:         newMoneyView(h.Amount),
		Status:         string(h.Status),
		TransactionID:  h.CapturedTransactionID,
		Movement:       h.Movement,
		ExpiresAt:      h.ExpiresAt,
		Metadata:       orEmpty(h.Metadata),
		CreatedAt:      h.CreatedAt,
	}
}

type trialBalanceRowView struct {
	AccountID   uuid.UUID `json:"account_id"`
	AccountName string    `json:"account_name"`
	AccountType string    `json:"account_type"`
	Asset       string    `json:"asset"`
	Debits      string    `json:"debits"`
	Credits     string    `json:"credits"`
	Net         string    `json:"net"`
}

type trialBalanceTotalView struct {
	Asset    string `json:"asset"`
	Debits   string `json:"debits"`
	Credits  string `json:"credits"`
	Balanced bool   `json:"balanced"`
}

type trialBalanceView struct {
	LedgerID uuid.UUID               `json:"ledger_id"`
	From     *time.Time              `json:"from,omitempty"`
	AsOf     time.Time               `json:"as_of"`
	Rows     []trialBalanceRowView   `json:"rows"`
	Totals   []trialBalanceTotalView `json:"totals"`
}

func newTrialBalanceView(tb domain.TrialBalance) trialBalanceView {
	out := trialBalanceView{
		LedgerID: tb.LedgerID,
		From:     tb.From,
		AsOf:     tb.AsOf,
		Rows:     make([]trialBalanceRowView, len(tb.Rows)),
		Totals:   make([]trialBalanceTotalView, len(tb.Totals)),
	}
	for i, r := range tb.Rows {
		out.Rows[i] = trialBalanceRowView{
			AccountID:   r.AccountID,
			AccountName: r.AccountName,
			AccountType: string(r.AccountType),
			Asset:       r.Asset,
			Debits:      strconv.FormatInt(r.Debits, 10),
			Credits:     strconv.FormatInt(r.Credits, 10),
			Net:         strconv.FormatInt(r.Debits-r.Credits, 10),
		}
	}
	for i, t := range tb.Totals {
		out.Totals[i] = trialBalanceTotalView{
			Asset:    t.Asset,
			Debits:   strconv.FormatInt(t.Debits, 10),
			Credits:  strconv.FormatInt(t.Credits, 10),
			Balanced: t.Balanced,
		}
	}
	return out
}

type consolidatedRowView struct {
	LedgerID uuid.UUID `json:"ledger_id"`
	trialBalanceRowView
}

type consolidatedTrialBalanceView struct {
	LedgerIDs  []uuid.UUID             `json:"ledger_ids"`
	From       *time.Time              `json:"from,omitempty"`
	AsOf       time.Time               `json:"as_of"`
	Rows       []consolidatedRowView   `json:"rows"`
	Eliminated []consolidatedRowView   `json:"eliminated"`
	Totals     []trialBalanceTotalView `json:"totals"`
}

func newConsolidatedTrialBalanceView(tb domain.ConsolidatedTrialBalance) consolidatedTrialBalanceView {
	rowViews := func(in []domain.ConsolidatedRow) []consolidatedRowView {
		out := make([]consolidatedRowView, len(in))
		for i, r := range in {
			out[i] = consolidatedRowView{LedgerID: r.LedgerID, trialBalanceRowView: newTrialBalanceView(domain.TrialBalance{Rows: []domain.TrialBalanceRow{r.TrialBalanceRow}}).Rows[0]}
		}
		return out
	}
	v := newTrialBalanceView(domain.TrialBalance{Totals: tb.Totals})
	return consolidatedTrialBalanceView{
		LedgerIDs: tb.LedgerIDs, From: tb.From, AsOf: tb.AsOf,
		Rows: rowViews(tb.Rows), Eliminated: rowViews(tb.Eliminated), Totals: v.Totals,
	}
}

// ---- statements ----------------------------------------------------------------

type assetBalanceView struct {
	Asset    string `json:"asset"`
	Exponent int    `json:"exponent"`
	Amount   string `json:"amount"`
}

func newAssetBalanceViews(balances []domain.AssetBalance) []assetBalanceView {
	out := make([]assetBalanceView, len(balances))
	for i, b := range balances {
		out[i] = assetBalanceView{
			Asset:    b.Asset,
			Exponent: domain.AssetExponent(b.Asset),
			Amount:   strconv.FormatInt(b.Units, 10),
		}
	}
	return out
}

type statementEntryView struct {
	ID             uuid.UUID `json:"id"`
	TransactionID  uuid.UUID `json:"transaction_id"`
	AccountID      uuid.UUID `json:"account_id"`
	AccountPath    string    `json:"account_path"`
	Reference      string    `json:"reference,omitempty"`
	Direction      string    `json:"direction"`
	Amount         moneyView `json:"amount"`
	EffectiveAt    time.Time `json:"effective_at"`
	RunningBalance string    `json:"running_balance"`
}

type statementPeriodView struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

type statementView struct {
	Account        accountView          `json:"account"`
	Period         statementPeriodView  `json:"period"`
	OpeningBalance []assetBalanceView   `json:"opening_balance"`
	Entries        []statementEntryView `json:"entries"`
	ClosingBalance []assetBalanceView   `json:"closing_balance"`
	NextCursor     *string              `json:"next_cursor"`
}

func newStatementView(st domain.Statement, limit int) statementView {
	out := statementView{
		Account:        newAccountView(st.Account),
		Period:         statementPeriodView{From: st.From, To: st.To},
		OpeningBalance: newAssetBalanceViews(st.Opening),
		ClosingBalance: newAssetBalanceViews(st.Closing),
	}
	entries, next := httpx.Window(st.Entries, limit, func(e domain.StatementEntry) httpx.Cursor {
		return httpx.Cursor{CreatedAt: e.EffectiveAt, ID: e.PostingID}
	})
	out.NextCursor = next
	out.Entries = make([]statementEntryView, len(entries))
	for i, e := range entries {
		out.Entries[i] = statementEntryView{
			ID:             e.PostingID,
			TransactionID:  e.TransactionID,
			AccountID:      e.AccountID,
			AccountPath:    e.AccountPath,
			Reference:      e.Reference,
			Direction:      string(e.Direction),
			Amount:         newMoneyView(e.Amount),
			EffectiveAt:    e.EffectiveAt,
			RunningBalance: strconv.FormatInt(e.Running, 10),
		}
	}
	return out
}

// ---- provider positions --------------------------------------------------------

type providerAssetPositionView struct {
	Asset     string      `json:"asset"`
	Exponent  int         `json:"exponent"`
	Net       string      `json:"net"`
	Direction string      `json:"direction"` // they_owe_us | we_owe_them | flat
	Accounts  []uuid.UUID `json:"accounts"`
}

type providerPositionView struct {
	Provider  string                      `json:"provider"`
	Positions []providerAssetPositionView `json:"positions"`
}

type providerPositionsResponse struct {
	Data []providerPositionView `json:"data"`
	Hint string                 `json:"hint,omitempty"`
}

// providerPositionsHint guides tenants that do not follow the naming
// convention: without it (or the metadata override) the report is empty.
const providerPositionsHint = "no provider accounts found: name accounts as " +
	"assets:provider:<name>:... (or liabilities:provider:<name>:...) or set metadata.provider on the account"

func positionDirection(net int64) string {
	switch {
	case net > 0:
		return "they_owe_us"
	case net < 0:
		return "we_owe_them"
	default:
		return "flat"
	}
}

func newProviderPositionsView(positions []domain.ProviderPosition) providerPositionsResponse {
	out := providerPositionsResponse{Data: make([]providerPositionView, len(positions))}
	for i, p := range positions {
		v := providerPositionView{
			Provider:  p.Provider,
			Positions: make([]providerAssetPositionView, len(p.Positions)),
		}
		for j, pos := range p.Positions {
			v.Positions[j] = providerAssetPositionView{
				Asset:     pos.Asset,
				Exponent:  domain.AssetExponent(pos.Asset),
				Net:       strconv.FormatInt(pos.Net, 10),
				Direction: positionDirection(pos.Net),
				Accounts:  pos.Accounts,
			}
		}
		out.Data[i] = v
	}
	if len(out.Data) == 0 {
		out.Hint = providerPositionsHint
	}
	return out
}

// listResponse is the standard paginated collection shape.
type listResponse[T any] struct {
	Data       []T     `json:"data"`
	NextCursor *string `json:"next_cursor"`
}

func orEmpty(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

type periodView struct {
	ID        uuid.UUID `json:"id"`
	LedgerID  uuid.UUID `json:"ledger_id"`
	Name      string    `json:"name"`
	StartsAt  time.Time `json:"starts_at"`
	EndsAt    time.Time `json:"ends_at"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// Checklist answers a transition that leaves the period closed (6.19).
	Checklist *checklistView `json:"checklist,omitempty"`
}

// closeItemsView is one checklist line; the age is of the oldest item, in
// whole seconds at generated_at.
type closeItemsView struct {
	Count            int64       `json:"count"`
	OldestAt         *time.Time  `json:"oldest_at"`
	OldestAgeSeconds *int64      `json:"oldest_age_seconds"`
	IDs              []uuid.UUID `json:"ids"`
}

type suspenseBalanceView struct {
	AccountID        uuid.UUID  `json:"account_id"`
	Path             string     `json:"path"`
	Asset            string     `json:"asset"`
	Balance          string     `json:"balance"`
	OldestAt         *time.Time `json:"oldest_at"`
	OldestAgeSeconds *int64     `json:"oldest_age_seconds"`
}

type checklistView struct {
	PeriodID              uuid.UUID             `json:"period_id"`
	AsOf                  time.Time             `json:"as_of"`
	GeneratedAt           time.Time             `json:"generated_at"`
	Clear                 bool                  `json:"clear"`
	BlocksHardClose       bool                  `json:"blocks_hard_close"`
	OpenMovements         closeItemsView        `json:"open_movements"`
	OpenMovementsByStatus map[string]int64      `json:"open_movements_by_status"`
	TransitResiduals      closeItemsView        `json:"transit_residuals"`
	ActiveHolds           closeItemsView        `json:"active_holds"`
	PendingAdjustments    closeItemsView        `json:"pending_adjustments"`
	Suspense              []suspenseBalanceView `json:"suspense"`
	Uncovered             []coverageRowView     `json:"uncovered"`
}

func ageSeconds(at *time.Time, now time.Time) *int64 {
	if at == nil {
		return nil
	}
	s := int64(now.Sub(*at) / time.Second)
	return &s
}

func newCloseItemsView(c domain.CloseItems, now time.Time) closeItemsView {
	ids := c.IDs
	if ids == nil {
		ids = []uuid.UUID{}
	}
	return closeItemsView{Count: c.Count, OldestAt: c.OldestAt, OldestAgeSeconds: ageSeconds(c.OldestAt, now), IDs: ids}
}

func newChecklistView(c domain.PeriodChecklist) checklistView {
	v := checklistView{
		PeriodID: c.PeriodID, AsOf: c.AsOf, GeneratedAt: c.GeneratedAt, Clear: c.Clear(),
		BlocksHardClose:       c.CheckClose(domain.PeriodTransition{To: domain.PeriodHardClosed}) != nil,
		OpenMovements:         newCloseItemsView(c.OpenMovements, c.GeneratedAt),
		OpenMovementsByStatus: c.OpenMovementsByStatus,
		TransitResiduals:      newCloseItemsView(c.TransitResiduals, c.GeneratedAt),
		ActiveHolds:           newCloseItemsView(c.ActiveHolds, c.GeneratedAt),
		PendingAdjustments:    newCloseItemsView(c.PendingAdjustments, c.GeneratedAt),
		Suspense:              make([]suspenseBalanceView, len(c.Suspense)),
		Uncovered:             newCoverageView(uuid.Nil, c.Uncovered).Data,
	}
	for i, s := range c.Suspense {
		v.Suspense[i] = suspenseBalanceView{AccountID: s.AccountID, Path: s.Path, Asset: s.Asset,
			Balance: strconv.FormatInt(s.Balance, 10), OldestAt: s.OldestAt, OldestAgeSeconds: ageSeconds(s.OldestAt, c.GeneratedAt)}
	}
	return v
}

func newPeriodView(p domain.AccountingPeriod) periodView {
	return periodView{
		ID:        p.ID,
		LedgerID:  p.LedgerID,
		Name:      p.Name,
		StartsAt:  p.StartsAt,
		EndsAt:    p.EndsAt,
		Status:    string(p.Status),
		CreatedAt: p.CreatedAt,
		UpdatedAt: p.UpdatedAt,
	}
}

type requestPostingView struct {
	AccountID uuid.UUID `json:"account_id"`
	Direction string    `json:"direction"`
	Amount    moneyView `json:"amount"`
}

type approvalView struct {
	Approver    string    `json:"approver"`
	RequestHash string    `json:"request_hash"`
	ApprovedAt  time.Time `json:"approved_at"`
}

// adjustmentRequestView carries the request_hash in hex: an approver sends it
// back verbatim to approve.
type adjustmentRequestView struct {
	ID              uuid.UUID            `json:"id"`
	LedgerID        uuid.UUID            `json:"ledger_id"`
	IdempotencyKey  string               `json:"idempotency_key"`
	Status          string               `json:"status"`
	RequestHash     string               `json:"request_hash"`
	Maker           string               `json:"maker"`
	Reference       string               `json:"reference,omitempty"`
	Description     string               `json:"description,omitempty"`
	EffectiveAt     time.Time            `json:"effective_at"`
	AdjustsPeriodID *uuid.UUID           `json:"adjusts_period_id"`
	Metadata        map[string]string    `json:"metadata"`
	Postings        []requestPostingView `json:"postings"`
	Approvals       []approvalView       `json:"approvals"`
	TransactionID   *uuid.UUID           `json:"transaction_id"`
	// Origin and AutoApproved: the reconciliation rule (6.20).
	Origin       *originView `json:"origin"`
	AutoApproved bool        `json:"auto_approved"`
	CreatedAt    time.Time   `json:"created_at"`
	UpdatedAt    time.Time   `json:"updated_at"`
}

type originView struct {
	SourceID    uuid.UUID `json:"source_id"`
	ExternalRef string    `json:"external_ref"`
}

func newOriginView(o *domain.AdjustmentOrigin) *originView {
	if o == nil {
		return nil
	}
	return &originView{SourceID: o.SourceID, ExternalRef: o.ExternalRef}
}

func newAdjustmentRequestView(r domain.AdjustmentRequest) adjustmentRequestView {
	v := adjustmentRequestView{
		AutoApproved:    r.AutoApproved(),
		ID:              r.ID,
		LedgerID:        r.LedgerID,
		IdempotencyKey:  r.IdempotencyKey,
		Status:          string(r.Status),
		RequestHash:     hex.EncodeToString(r.RequestHash),
		Maker:           r.Maker,
		Reference:       r.Reference,
		Description:     r.Description,
		EffectiveAt:     r.EffectiveAt,
		AdjustsPeriodID: r.AdjustsPeriodID,
		Origin:          newOriginView(r.Origin),
		Metadata:        orEmpty(r.Metadata),
		Postings:        make([]requestPostingView, len(r.Postings)),
		Approvals:       make([]approvalView, len(r.Approvals)),
		TransactionID:   r.TransactionID,
		CreatedAt:       r.CreatedAt,
		UpdatedAt:       r.UpdatedAt,
	}
	for i, p := range r.Postings {
		v.Postings[i] = requestPostingView{AccountID: p.AccountID, Direction: string(p.Direction), Amount: newMoneyView(p.Amount)}
	}
	for i, a := range r.Approvals {
		v.Approvals[i] = approvalView{Approver: a.Approver, RequestHash: hex.EncodeToString(a.RequestHash), ApprovedAt: a.ApprovedAt}
	}
	return v
}

type fxQuoteView struct {
	ID         uuid.UUID `json:"id"`
	BaseAsset  string    `json:"base_asset"`
	QuoteAsset string    `json:"quote_asset"`
	Rate       string    `json:"rate"`
	Source     string    `json:"source"`
	QuotedAt   time.Time `json:"quoted_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	CreatedAt  time.Time `json:"created_at"`
}

func newFXQuoteView(q domain.FXQuote) fxQuoteView {
	return fxQuoteView{
		ID: q.ID, BaseAsset: q.BaseAsset, QuoteAsset: q.QuoteAsset, Rate: q.Rate, Source: q.Source,
		QuotedAt: q.QuotedAt, ExpiresAt: q.ExpiresAt, CreatedAt: q.CreatedAt,
	}
}

type postingGroupView struct {
	ID             uuid.UUID           `json:"id"`
	LedgerID       uuid.UUID           `json:"ledger_id"`
	IdempotencyKey string              `json:"idempotency_key"`
	Reference      string              `json:"reference,omitempty"`
	Description    string              `json:"description,omitempty"`
	FX             *domain.GroupFX     `json:"fx"`
	Movement       *domain.MovementRef `json:"movement"`
	Transactions   []transactionView   `json:"transactions"`
	CreatedAt      time.Time           `json:"created_at"`
}

func newPostingGroupView(g domain.PostingGroup) postingGroupView {
	v := postingGroupView{
		ID: g.ID, LedgerID: g.LedgerID, IdempotencyKey: g.IdempotencyKey, Reference: g.Reference,
		Description: g.Description, FX: g.FX, Movement: g.Movement, CreatedAt: g.CreatedAt,
		Transactions: make([]transactionView, len(g.Transactions)),
	}
	for i, t := range g.Transactions {
		v.Transactions[i] = newTransactionView(t)
	}
	return v
}

// postingGroupRequestView carries the request_hash in hex: an approver sends it
// back verbatim to approve. The batch itself is not echoed: it can be thousands
// of lines, and the executed group (group_id) lists every member.
type postingGroupRequestView struct {
	ID             uuid.UUID      `json:"id"`
	LedgerID       uuid.UUID      `json:"ledger_id"`
	IdempotencyKey string         `json:"idempotency_key"`
	Status         string         `json:"status"`
	RequestHash    string         `json:"request_hash"`
	Maker          string         `json:"maker"`
	Members        int            `json:"members"`
	Approvals      []approvalView `json:"approvals"`
	GroupID        *uuid.UUID     `json:"group_id"`
	CreatedAt      time.Time      `json:"created_at"`
	UpdatedAt      time.Time      `json:"updated_at"`
}

func newPostingGroupRequestView(r domain.PostingGroupRequest) postingGroupRequestView {
	v := postingGroupRequestView{
		ID: r.ID, LedgerID: r.LedgerID, IdempotencyKey: r.IdempotencyKey, Status: string(r.Status),
		RequestHash: hex.EncodeToString(r.RequestHash), Maker: r.Maker, Members: r.Members,
		Approvals: make([]approvalView, len(r.Approvals)), GroupID: r.GroupID,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
	for i, a := range r.Approvals {
		v.Approvals[i] = approvalView{Approver: a.Approver, RequestHash: hex.EncodeToString(a.RequestHash), ApprovedAt: a.ApprovedAt}
	}
	return v
}

type postingRuleView struct {
	ID          uuid.UUID           `json:"id"`
	LedgerID    uuid.UUID           `json:"ledger_id"`
	EventType   string              `json:"event_type"`
	Version     int                 `json:"version"`
	Description string              `json:"description,omitempty"`
	Computed    []domain.RuleAmount `json:"computed,omitempty"`
	Lines       []domain.RuleLine   `json:"lines"`
	FX          *domain.RuleFX      `json:"fx,omitempty"`
	RuleHash    string              `json:"rule_hash"`
	CreatedAt   time.Time           `json:"created_at"`
}

func newPostingRuleView(r domain.PostingRule) postingRuleView {
	return postingRuleView{
		ID: r.ID, LedgerID: r.LedgerID, EventType: r.EventType, Version: r.Version, Description: r.Description,
		Computed: r.Computed, Lines: r.Lines, FX: r.FX, RuleHash: hex.EncodeToString(r.RuleHash), CreatedAt: r.CreatedAt,
	}
}

type postingEventView struct {
	ID             uuid.UUID                  `json:"id"`
	LedgerID       uuid.UUID                  `json:"ledger_id"`
	EventType      string                     `json:"event_type"`
	IdempotencyKey string                     `json:"idempotency_key"`
	RuleID         uuid.UUID                  `json:"rule_id"`
	RuleVersion    int                        `json:"rule_version"`
	Asset          string                     `json:"asset,omitempty"`
	Amounts        map[string]string          `json:"amounts"`
	Accounts       map[string]uuid.UUID       `json:"accounts"`
	Lists          map[string][]eventItemView `json:"lists,omitempty"`
	FXQuoteID      *uuid.UUID                 `json:"fx_quote_id,omitempty"`
	PostingGroupID *uuid.UUID                 `json:"posting_group_id,omitempty"`
	Movement       *domain.MovementRef        `json:"movement"`
	Transaction    transactionView            `json:"transaction"`
	CreatedAt      time.Time                  `json:"created_at"`
}

// eventItemView is one item of an event's list, amounts as strings.
type eventItemView struct {
	Amounts  map[string]string    `json:"amounts"`
	Accounts map[string]uuid.UUID `json:"accounts"`
}

func formatAmounts(m map[string]int64) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = strconv.FormatInt(v, 10)
	}
	return out
}

func newPostingEventView(ev domain.PostingEvent, t domain.Transaction) postingEventView {
	amounts := formatAmounts(ev.Params.Amounts)
	var lists map[string][]eventItemView
	for name, items := range ev.Params.Lists {
		if lists == nil {
			lists = map[string][]eventItemView{}
		}
		for _, it := range items {
			lists[name] = append(lists[name], eventItemView{Amounts: formatAmounts(it.Amounts), Accounts: it.Accounts})
		}
	}
	accounts := ev.Params.Accounts
	if accounts == nil {
		accounts = map[string]uuid.UUID{}
	}
	return postingEventView{
		ID: ev.ID, LedgerID: ev.LedgerID, EventType: ev.EventType, IdempotencyKey: ev.IdempotencyKey,
		RuleID: ev.RuleID, RuleVersion: ev.RuleVersion, Asset: ev.Params.Asset, Amounts: amounts,
		Accounts: accounts, Lists: lists, FXQuoteID: ev.Params.FXQuoteID,
		PostingGroupID: ev.PostingGroupID, Movement: t.Movement, Transaction: newTransactionView(t), CreatedAt: ev.CreatedAt,
	}
}

type transferSideView struct {
	LedgerID     uuid.UUID       `json:"ledger_id"`
	DueAccountID uuid.UUID       `json:"due_account_id"`
	Transaction  transactionView `json:"transaction"`
}

type ledgerTransferView struct {
	ID             uuid.UUID        `json:"id"`
	IdempotencyKey string           `json:"idempotency_key"`
	Reference      string           `json:"reference,omitempty"`
	Description    string           `json:"description,omitempty"`
	Source         transferSideView `json:"source"`
	Target         transferSideView `json:"target"`
	FX             *domain.GroupFX  `json:"fx"`
	CreatedAt      time.Time        `json:"created_at"`
}

func newLedgerTransferView(t domain.LedgerTransfer) ledgerTransferView {
	side := func(s domain.TransferSide) transferSideView {
		return transferSideView{LedgerID: s.LedgerID, DueAccountID: s.DueAccountID, Transaction: newTransactionView(s.Transaction)}
	}
	return ledgerTransferView{
		ID: t.ID, IdempotencyKey: t.IdempotencyKey, Reference: t.Reference, Description: t.Description,
		Source: side(t.Source), Target: side(t.Target), FX: t.FX, CreatedAt: t.CreatedAt,
	}
}

type ledgerTransferReversalView struct {
	TransferID uuid.UUID       `json:"transfer_id"`
	Source     transactionView `json:"source"`
	Target     transactionView `json:"target"`
}

func newLedgerTransferReversalView(r domain.LedgerTransferReversal) ledgerTransferReversalView {
	return ledgerTransferReversalView{TransferID: r.TransferID, Source: newTransactionView(r.Source), Target: newTransactionView(r.Target)}
}

// ---- Provider exposure (ADR-020) ---------------------------------------------------

type providerExposureRowView struct {
	Provider string `json:"provider"`
	Asset    string `json:"asset"`
	Exponent int    `json:"exponent"`
	// Custody is customer money physically at the provider; Own is the
	// platform's own money there; Claims never counts as backing.
	Custody string `json:"custody"`
	Claims  string `json:"claims"`
	Own     string `json:"own"`
	Payable string `json:"payable"`
}

type backingBreakView struct {
	Kind     string `json:"kind"`
	Provider string `json:"provider,omitempty"`
	Asset    string `json:"asset"`
	Exponent int    `json:"exponent"`
	Amount   string `json:"amount"`
}

type providerExposureView struct {
	LedgerID       uuid.UUID              `json:"ledger_id"`
	AsOf           *time.Time             `json:"as_of,omitempty"`
	LossAllocation *domain.LossAllocation `json:"loss_allocation"`
	// Backed is false when Breaks is not empty.
	Backed bool                      `json:"backed"`
	Breaks []backingBreakView        `json:"breaks"`
	Data   []providerExposureRowView `json:"data"`
}

func newProviderExposureView(rep app.ProviderExposureReport) providerExposureView {
	v := providerExposureView{
		LedgerID: rep.Ledger.ID, LossAllocation: newLedgerView(rep.Ledger).LossAllocation,
		Backed: len(rep.Breaks) == 0,
		Breaks: make([]backingBreakView, len(rep.Breaks)),
		Data:   make([]providerExposureRowView, len(rep.Providers)),
	}
	for i, b := range rep.Breaks {
		v.Breaks[i] = backingBreakView{Kind: b.Kind, Provider: b.Provider, Asset: b.Asset,
			Exponent: domain.AssetExponent(b.Asset), Amount: strconv.FormatInt(b.Amount, 10)}
	}
	for i, p := range rep.Providers {
		v.Data[i] = providerExposureRowView{Provider: p.Provider, Asset: p.Asset, Exponent: domain.AssetExponent(p.Asset),
			Custody: strconv.FormatInt(p.Custody, 10), Claims: strconv.FormatInt(p.Claims, 10),
			Own: strconv.FormatInt(p.Own, 10), Payable: strconv.FormatInt(p.Payable, 10)}
	}
	return v
}

type providerShareView struct {
	Provider string `json:"provider"`
	Amount   string `json:"amount"`
}

type holderExposureView struct {
	// Holder is "" for customer liabilities that name no holder.
	Holder   string              `json:"holder"`
	Asset    string              `json:"asset"`
	Exponent int                 `json:"exponent"`
	Balance  string              `json:"balance"`
	Shares   []providerShareView `json:"shares"`
	Unplaced string              `json:"unplaced"`
}

type exposureMatrixView struct {
	LedgerID       uuid.UUID             `json:"ledger_id"`
	AsOf           *time.Time            `json:"as_of,omitempty"`
	LossAllocation domain.LossAllocation `json:"loss_allocation"`
	Data           []holderExposureView  `json:"data"`
}

func newExposureMatrixView(rep app.ExposureMatrixReport) exposureMatrixView {
	v := exposureMatrixView{LedgerID: rep.Ledger.ID, LossAllocation: rep.Ledger.LossAllocation,
		Data: make([]holderExposureView, len(rep.Rows))}
	for i, r := range rep.Rows {
		shares := make([]providerShareView, len(r.Shares))
		for j, s := range r.Shares {
			shares[j] = providerShareView{Provider: s.Provider, Amount: strconv.FormatInt(s.Amount, 10)}
		}
		v.Data[i] = holderExposureView{Holder: r.Holder, Asset: r.Asset, Exponent: domain.AssetExponent(r.Asset),
			Balance: strconv.FormatInt(r.Balance, 10), Shares: shares, Unplaced: strconv.FormatInt(r.Unplaced, 10)}
	}
	return v
}
