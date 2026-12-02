package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/alexey-va/my-utils-api/internal/business"
	"github.com/alexey-va/my-utils-api/internal/config"
	"github.com/alexey-va/my-utils-api/internal/store"
	"github.com/alexey-va/my-utils-api/internal/workout"
	"github.com/google/uuid"
)

type reconcileBalance struct {
	Party            string `json:"party"`
	OutstandingMinor int64  `json:"outstandingMinor"`
}

type reconcileInvoice struct {
	Party            string `json:"party"`
	Number           string `json:"number"`
	IssueDate        string `json:"issueDate"`
	PeriodStart      string `json:"periodStart"`
	PeriodEnd        string `json:"periodEnd"`
	AmountMinor      int64  `json:"amountMinor"`
	PaidMinor        int64  `json:"paidMinor"`
	OutstandingMinor int64  `json:"outstandingMinor"`
	Status           string `json:"status"`
}

type reconcilePayment struct {
	Classification string   `json:"classification"`
	Date           string   `json:"date"`
	Party          string   `json:"party"`
	AmountMinor    int64    `json:"amountMinor"`
	Invoices       []string `json:"invoices,omitempty"`
}

func runBusinessReconcile(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("business-reconcile", flag.ContinueOnError)
	refresh := flags.Bool("sync", false, "refresh the bank statement before reporting")
	from := flags.String("from", "", "with --sync, explicitly set a new statement coverage start (YYYY-MM-DD)")
	asJSON := flags.Bool("json", false, "write bank coverage, balances and receipts as JSON")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("business-reconcile takes no positional arguments")
	}
	if *from != "" && !*refresh {
		return errors.New("--from requires --sync")
	}
	owner, err := uuid.Parse(os.Getenv("BUSINESS_WORKSPACE_OWNER_ID"))
	if err != nil || owner == uuid.Nil {
		return errors.New("BUSINESS_WORKSPACE_OWNER_ID must identify the business administrator")
	}
	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 110*time.Second)
	defer cancel()
	pool, err := store.Open(ctx, cfg.Postgres.URL())
	if err != nil {
		return errors.New("cannot connect to the My Utils database")
	}
	defer pool.Close()

	user, err := store.NewUserStore(pool).FindByID(ctx, owner.String())
	if err != nil || user.Role != "ADMIN" || user.MustChangePassword {
		return errors.New("business workspace owner must be a ready administrator")
	}
	client, err := business.NewBankClient(nil)
	if err != nil {
		return err
	}
	service, err := business.NewService(pool, cfg.JWT.Secret, client)
	if err != nil {
		return err
	}
	if *refresh {
		if *from == "" {
			_, err = service.SyncRecent(ctx, owner.String())
		} else {
			today := time.Now().In(time.FixedZone("MSK", 3*3600)).Format(time.DateOnly)
			_, err = service.Sync(ctx, owner.String(), *from, today)
		}
		if err != nil {
			var domainError *workout.Error
			if errors.As(err, &domainError) {
				return fmt.Errorf("выписка Точки — %s", domainError.Message)
			}
			return errors.New("не удалось обновить выписку Точки")
		}
	}
	workspace, err := service.Workspace(ctx, owner.String(), "all", "")
	if err != nil {
		return errors.New("cannot read the business workspace")
	}
	return writeBusinessReconcile(out, workspace, time.Now(), *asJSON)
}

func writeBusinessReconcile(out io.Writer, workspace business.Workspace, now time.Time, asJSON bool) error {
	moscow := time.FixedZone("MSK", 3*3600)
	today := now.In(moscow).Format(time.DateOnly)
	bank := workspace.Bank
	synced, err := time.Parse(time.RFC3339, bank.LastSyncedAt)
	if err != nil || !bank.Connected || bank.Error != "" || bank.AccountCount == 0 ||
		bank.CoverageStart == "" || bank.CoverageEnd != today || synced.In(moscow).Format(time.DateOnly) != today {
		return fmt.Errorf("нет подтверждённой выписки Точки на %s (последняя дата покрытия: %q)", today, bank.CoverageEnd)
	}

	partyNames := make(map[string]string, len(workspace.Counterparties))
	balances := []reconcileBalance{}
	for _, party := range workspace.Counterparties {
		partyNames[party.ID] = party.Name
		if party.OutstandingMinor > 0 {
			balances = append(balances, reconcileBalance{party.Name, party.OutstandingMinor})
		}
	}
	sort.SliceStable(balances, func(i, j int) bool {
		return balances[i].OutstandingMinor > balances[j].OutstandingMinor
	})

	invoiceNumbers := make(map[string]string, len(workspace.Invoices))
	invoices := make([]reconcileInvoice, 0, len(workspace.Invoices))
	for _, invoice := range workspace.Invoices {
		invoiceNumbers[invoice.ID] = fmt.Sprintf("№%s от %s", invoice.Number, invoice.IssueDate)
		invoices = append(invoices, reconcileInvoice{
			Party: partyNames[invoice.CounterpartyID], Number: invoice.Number,
			IssueDate: invoice.IssueDate, PeriodStart: invoice.PeriodStart, PeriodEnd: invoice.PeriodEnd,
			AmountMinor: invoice.AmountMinor, PaidMinor: invoice.PaidMinor,
			OutstandingMinor: invoice.OutstandingMinor, Status: invoice.Status,
		})
	}
	payments := []reconcilePayment{}
	for _, payment := range workspace.Payments {
		if payment.Source != "tochka" {
			continue
		}
		row := reconcilePayment{
			Date: payment.Date, Party: payment.CounterpartyName,
			AmountMinor: payment.AmountMinor, Classification: payment.Classification,
		}
		for _, allocation := range payment.Allocations {
			if invoice := invoiceNumbers[allocation.InvoiceID]; invoice != "" {
				row.Invoices = append(row.Invoices, invoice)
			}
		}
		if historical := invoiceNumbers[payment.HistoricalInvoiceID]; historical != "" {
			row.Invoices = append(row.Invoices, historical)
		}
		payments = append(payments, row)
	}
	if asJSON {
		return json.NewEncoder(out).Encode(struct {
			Bank     business.Bank      `json:"bank"`
			Summary  business.Summary   `json:"summary"`
			Balances []reconcileBalance `json:"balances"`
			Invoices []reconcileInvoice `json:"invoices"`
			Payments []reconcilePayment `json:"payments"`
		}{bank, workspace.Summary, balances, invoices, payments})
	}

	buffered := bufio.NewWriter(out)
	out = buffered
	fmt.Fprintf(out, "Выписка Точки с %s по %s, обновлена в %s МСК\n",
		bank.CoverageStart, bank.CoverageEnd, synced.In(moscow).Format("15:04"))
	if !workspace.Summary.ReconciliationComplete {
		fmt.Fprintln(out, "Сверка счетов неполная. Ниже остатки по данным реестра.")
	}
	fmt.Fprintf(out, "Остаток по счетам — %s\n", formatKopecks(workspace.Summary.OutstandingMinor))
	for _, row := range balances {
		fmt.Fprintf(out, "%s — %s\n", terminalLabel(row.Party), formatKopecks(row.OutstandingMinor))
	}
	if len(payments) > 0 {
		fmt.Fprintln(out, "Последние поступления")
		for _, payment := range payments[:min(len(payments), 5)] {
			fmt.Fprintf(out, "%s %s — %s", payment.Date, terminalLabel(payment.Party), formatKopecks(payment.AmountMinor))
			if len(payment.Invoices) > 0 {
				fmt.Fprint(out, " · ", terminalLabel(strings.Join(payment.Invoices, ", ")))
			}
			fmt.Fprintln(out)
		}
	}
	return buffered.Flush()
}

func terminalLabel(value string) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, value)
}

func formatKopecks(amount int64) string {
	if amount%100 == 0 {
		return fmt.Sprintf("%d ₽", amount/100)
	}
	return fmt.Sprintf("%d,%02d ₽", amount/100, amount%100)
}
