package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/alexey-va/my-utils-api/internal/business"
)

func TestBusinessReconcileReportUsesCurrentMoscowStatement(t *testing.T) {
	now := time.Date(2026, 12, 1, 21, 25, 0, 0, time.UTC)
	workspace := business.Workspace{
		Bank: business.Bank{
			Connected: true, AccountCount: 1, LastSyncedAt: "2026-12-01T21:24:00Z",
			CoverageStart: "2026-01-01", CoverageEnd: "2026-12-02",
		},
		Summary: business.Summary{OutstandingMinor: 12345, ReconciliationComplete: true},
		Counterparties: []business.CounterpartyView{
			{Counterparty: business.Counterparty{Name: "Closed and excluded"}},
			{Counterparty: business.Counterparty{Name: "Payer"}, OutstandingMinor: 12345},
		},
		Invoices: []business.InvoiceView{
			{Invoice: business.Invoice{ID: "invoice-2", Number: "2", IssueDate: "2026-09-01"}},
		},
		Payments: []business.PaymentView{
			{
				Payment: business.Payment{
					Source: "tochka", Date: "2026-12-01", CounterpartyName: "Paid tenant",
					AmountMinor: 87655, AccountLabel: "private account details",
				},
				Allocations: []business.Allocation{{InvoiceID: "invoice-2"}},
			},
			{Payment: business.Payment{Source: "manual", CounterpartyName: "Manual and excluded"}},
		},
	}
	var out bytes.Buffer
	if err := writeBusinessReconcile(&out, workspace, now, true); err != nil {
		t.Fatal(err)
	}
	var report struct {
		Balances []reconcileBalance
		Payments []reconcilePayment
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Balances) != 1 || report.Balances[0].OutstandingMinor != 12345 ||
		len(report.Payments) != 1 || len(report.Payments[0].Invoices) != 1 || report.Payments[0].Invoices[0] != "№2 от 2026-09-01" ||
		strings.Contains(out.String(), "private account details") {
		t.Fatalf("unexpected report: %s", &out)
	}

	out.Reset()
	workspace.Bank.CoverageEnd = "2026-12-01"
	if err := writeBusinessReconcile(&out, workspace, now, false); err == nil || out.Len() != 0 {
		t.Fatalf("stale bank snapshot returned a report: %q, err=%v", out.String(), err)
	}
}
