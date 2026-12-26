package business

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var errServiceActAlreadyStored = errors.New("service act already stored")

// Originals belong to their billing period even for a partial month. Other
// months must be fully covered by the same issued invoice.
func (invoice Invoice) AppliesToMonth(period string) bool {
	start, end, err := periodDates(period)
	return err == nil && invoice.IsCurrent && confirmedInvoice(invoice) &&
		(invoice.Period == period || invoice.PeriodStart <= start && invoice.PeriodEnd >= end)
}

// An explicit monthly attachment takes precedence over a previously generated act.
func (invoice Invoice) MonthlyActPDFReference(period string) (Document, bool) {
	if !invoice.AppliesToMonth(period) {
		return Document{}, false
	}
	var fallback Document
	for _, document := range invoice.Documents {
		if document.Kind != "act" || document.MIMEType != "application/pdf" {
			continue
		}
		if document.ActPeriod == period {
			return document, true
		}
		if document.ActPeriod == "" && invoice.Period == period &&
			(fallback.ID == "" || fallback.GeneratedServiceAct) {
			fallback = document
		}
	}
	return fallback, fallback.ID != ""
}

func (s *Service) ServiceActPDF(ctx context.Context, owner, invoiceID, period string) (File, error) {
	if _, _, err := periodDates(period); err != nil {
		return File{}, err
	}
	var file File
	err := s.mutate(ctx, owner, func(current *state, tx pgx.Tx) error {
		var invoice *Invoice
		for i := range current.Invoices {
			candidate := &current.Invoices[i]
			if candidate.ID == invoiceID && candidate.AppliesToMonth(period) {
				invoice = candidate
				break
			}
		}
		if invoice == nil {
			return missing("Счёт за указанный период не найден")
		}
		if document, ok := invoice.MonthlyActPDFReference(period); ok {
			file.Document = document
			return errServiceActAlreadyStored
		}
		if invoice.Period != period {
			return missing("Месячный акт не найден")
		}
		party, ok := findParty(*current, invoice.CounterpartyID)
		if !ok {
			return missing("Плательщик не найден")
		}
		today := s.now().In(s.calendarZone).Format(time.DateOnly)
		if invoice.PeriodEnd > today || party.Inactive {
			return conflict("Проверьте период и статус счёта")
		}
		data, err := renderBillingPDF(current.Seller, party, *invoice, true)
		if err != nil {
			return err
		}
		document, err := saveFile(ctx, tx, owner, uuid.NewString(), "Акт услуг "+period+".pdf", "application/pdf", data)
		if err != nil {
			return err
		}
		document.Kind = "act"
		document.GeneratedServiceAct = true
		invoice.Documents = append(invoice.Documents, document)
		file = File{Document: document, Data: data}
		return nil
	})
	if errors.Is(err, errServiceActAlreadyStored) {
		// The transaction released the workspace lock without rewriting the ledger.
		stored, err := s.File(ctx, owner, file.ID)
		if err != nil {
			return File{}, err
		}
		file.Data = stored.Data
		return file, nil
	}
	if err != nil {
		return File{}, err
	}
	return file, nil
}
