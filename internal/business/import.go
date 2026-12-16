package business

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

func (s *Service) Import(ctx context.Context, owner string, request ImportRequest) (ImportResult, error) {
	var result ImportResult
	if len(request.Documents) > 2000 || len(request.Invoices) > 2000 || len(request.Counterparties) > 250 || len(request.TenantGroups) > 250 || len(request.Payments) > 10000 {
		return result, invalid("Слишком большой пакет импорта")
	}
	err := s.mutate(ctx, owner, func(current *state, tx pgx.Tx) error {
		if request.Seller.Name != "" {
			if err := validateSeller(request.Seller); err != nil {
				return err
			}
			current.Seller = request.Seller
		}
		partyIDs := map[string]bool{}
		for _, party := range request.Counterparties {
			if partyIDs[party.ID] {
				return conflict("Повторяется идентификатор плательщика в импорте")
			}
			partyIDs[party.ID] = true
			if err := normalizeParty(&party); err != nil {
				return err
			}
			index := -1
			for i, old := range current.Counterparties {
				if old.ID == party.ID {
					index = i
					// Activity is maintained separately from imported billing details.
					party.Inactive = old.Inactive
					for _, template := range old.Templates {
						found := false
						for _, updated := range party.Templates {
							if updated.ID == template.ID {
								found = true
							}
						}
						if !found {
							party.Templates = append(party.Templates, template)
						}
					}
					break
				}
			}
			if index < 0 {
				current.Counterparties = append(current.Counterparties, party)
			} else {
				current.Counterparties[index] = party
			}
		}
		importedGroups := map[string]bool{}
		for _, group := range request.TenantGroups {
			if importedGroups[group.ID] {
				return conflict("Повторяется идентификатор группы арендатора в импорте")
			}
			importedGroups[group.ID] = true
			group.Name, group.Email = strings.TrimSpace(group.Name), strings.TrimSpace(group.Email)
			index := slices.IndexFunc(current.TenantGroups, func(old TenantGroup) bool { return old.ID == group.ID })
			if index < 0 {
				current.TenantGroups = append(current.TenantGroups, group)
			} else {
				current.TenantGroups[index] = group
			}
		}
		files := map[string]Document{}
		var importedBytes int
		for _, item := range request.Documents {
			if _, duplicate := files[item.ID]; duplicate {
				return conflict("Повторяется идентификатор документа в импорте")
			}
			document, err := importedFile(ctx, tx, owner, item)
			if err != nil {
				return err
			}
			importedBytes += document.Size
			if importedBytes > 64<<20 {
				return invalid("Документы пакета превышают 64 МБ")
			}
			files[item.ID] = document
		}
		invoiceIDs := map[string]bool{}
		for _, invoice := range request.Invoices {
			if invoiceIDs[invoice.ID] {
				return conflict("Повторяется идентификатор счёта в импорте")
			}
			invoiceIDs[invoice.ID] = true
			index := slices.IndexFunc(current.Invoices, func(stored Invoice) bool { return stored.ID == invoice.ID })
			if index >= 0 && invoice.CreatedAt == "" {
				invoice.CreatedAt = current.Invoices[index].CreatedAt
			}
			if err := normalizeInvoice(&invoice, s.now()); err != nil {
				return err
			}
			if invoice.ProviderState == "" {
				invoice.ProviderState = "imported"
			}
			if invoice.Provider != "local" || invoice.BankDocumentID != "" {
				return invalid("Импорт не может создавать банковские операции")
			}
			for i, reference := range invoice.Documents {
				if reference.Kind != "invoice" && reference.Kind != "act" && reference.Kind != "other" {
					return invalid("Неизвестный вид документа")
				}
				if reference.ActPeriod != "" {
					if reference.Kind != "act" {
						return invalid("Период можно указать только для акта")
					}
					start, end, err := periodDates(reference.ActPeriod)
					if err != nil {
						return err
					}
					if start < invoice.PeriodStart || end > invoice.PeriodEnd {
						return invalid("Месяц акта должен входить в период оказания услуг")
					}
				}
				metadata, found := files[reference.ID]
				if !found {
					err := tx.QueryRow(ctx, `SELECT id,filename,mime_type,sha256,octet_length(data) FROM business_files WHERE owner_id=$1::uuid AND id=$2`, owner, reference.ID).Scan(&metadata.ID, &metadata.Filename, &metadata.MIMEType, &metadata.SHA256, &metadata.Size)
					if errors.Is(err, pgx.ErrNoRows) {
						return invalid("В импорте отсутствует файл документа")
					}
					if err != nil {
						return err
					}
				}
				metadata.Kind = reference.Kind
				metadata.ActPeriod = reference.ActPeriod
				invoice.Documents[i] = metadata
			}
			if index >= 0 {
				if err := mergeImportedInvoice(current, index, invoice); err != nil {
					return err
				}
				continue
			}
			current.Invoices = append(current.Invoices, invoice)
		}
		paymentIDs := map[string]bool{}
		newPayments := []Payment{}
		for _, payment := range request.Payments {
			payment.BankConfirmed = false
			if paymentIDs[payment.ID] {
				return conflict("Повторяется идентификатор платежа в импорте")
			}
			paymentIDs[payment.ID] = true
			if err := normalizePayment(&payment); err != nil {
				return err
			}
			if exists, err := mergeExistingPayment(current, payment); err != nil {
				return err
			} else if exists {
				continue
			}
			current.Payments = append(current.Payments, payment)
			newPayments = append(newPayments, payment)
		}
		if err := markHistoricalPayments(current, request.HistoricalPaymentIDs); err != nil {
			return err
		}
		automaticAllocations(current, newPayments)
		if request.Bank != nil && (request.Bank.CoverageStart != "" || request.Bank.CoverageEnd != "") {
			if !validDate(request.Bank.CoverageStart) || !validDate(request.Bank.CoverageEnd) || request.Bank.CoverageStart > request.Bank.CoverageEnd {
				return invalid("Неверный период выписки")
			}
			addCoverage(current, request.Bank.CoverageStart, request.Bank.CoverageEnd)
			if request.Bank.AccountCount < 0 || request.Bank.AccountCount > 20 {
				return invalid("Неверное число банковских счетов")
			}
			current.Bank.AccountCount = max(current.Bank.AccountCount, request.Bank.AccountCount)
			if request.Bank.LastSyncedAt != "" {
				if _, err := time.Parse(time.RFC3339, request.Bank.LastSyncedAt); err != nil {
					return invalid("Неверное время выписки")
				}
				if request.Bank.LastSyncedAt > current.Bank.LastSyncedAt {
					current.Bank.LastSyncedAt = request.Bank.LastSyncedAt
				}
			}
		}
		result.CounterpartyCount, result.InvoiceCount, result.PaymentCount = len(current.Counterparties), len(current.Invoices), len(current.Payments)
		return tx.QueryRow(ctx, `SELECT count(*) FROM business_files WHERE owner_id=$1::uuid`, owner).Scan(&result.DocumentCount)
	})
	return result, err
}

func mergeImportedInvoice(current *state, index int, invoice Invoice) error {
	const immutable = "Сохранённый счёт неизменяем: используйте отдельную архивную версию"
	stored := &current.Invoices[index]
	references := invoice.Documents
	storedFields := *stored
	storedFields.Documents, invoice.Documents = nil, nil
	if !reflect.DeepEqual(storedFields, invoice) {
		return conflict(immutable)
	}

	allowMonthlyActs := stored.IsCurrent && confirmedInvoice(*stored)
	documents := slices.Clone(stored.Documents)
	next := 0
	for i, document := range stored.Documents {
		// A generated act can be absent from an import of the original files.
		if document.GeneratedServiceAct && (next == len(references) || document.ID != references[next].ID) {
			continue
		}
		if next == len(references) {
			return conflict(immutable)
		}
		reference := references[next]
		next++
		reference.GeneratedServiceAct = document.GeneratedServiceAct
		if reference == document {
			continue
		}
		if !allowMonthlyActs || document.GeneratedServiceAct || document.ActPeriod != "" || reference.ActPeriod == "" {
			return conflict(immutable)
		}
		document.ActPeriod = reference.ActPeriod
		if document != reference {
			return conflict(immutable)
		}
		documents[i] = document
	}

	for _, reference := range references[next:] {
		if !allowMonthlyActs || reference.Kind != "act" || reference.ActPeriod == "" {
			return conflict(immutable)
		}
		documents = append(documents, reference)
	}
	stored.Documents = documents
	return nil
}
