package businessbot

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/alexey-va/my-utils-api/internal/business"
	"github.com/alexey-va/my-utils-api/internal/openrouter"
)

func assistantFixture() business.Workspace {
	item := business.LineItem{Description: "fixture-private-item", Quantity: "1", Unit: "усл.", PriceMinor: 12345, AmountMinor: 12345}
	return business.Workspace{
		Seller: business.Seller{Name: "fixture-private-seller", BankAccount: "fixture-private-account"},
		Counterparties: []business.CounterpartyView{
			{Counterparty: business.Counterparty{
				ID: "alpha", Name: "Альфа", INN: "fixture-private-inn", Address: "fixture-private-address",
				Contacts:  []business.Contact{{Email: "fixture-private-contact"}},
				Templates: []business.InvoiceTemplate{{ID: "rent", Label: "Аренда", Basis: "fixture-private-basis", Items: []business.LineItem{item}}},
			}},
			{Counterparty: business.Counterparty{ID: "beta", Name: "Бета", Templates: []business.InvoiceTemplate{{ID: "other", Label: "Бета аренда", Items: []business.LineItem{item}}}}},
		},
		Invoices: []business.InvoiceView{{Invoice: business.Invoice{
			ID: "fixture-private-invoice", CounterpartyID: "alpha", TemplateID: "rent", Period: "2026-09", IsCurrent: true,
			Number: "7", Provider: "local", ProviderState: "imported", PeriodStart: "2026-09-01", PeriodEnd: "2026-09-30",
			Documents: []business.Document{{ID: "fixture-private-document", Kind: "invoice", MIMEType: "application/pdf"}},
		}}},
		Payments: []business.PaymentView{{Payment: business.Payment{Description: "fixture-private-payment"}}},
		Bank:     business.Bank{Error: "fixture-private-bank"},
		Summary:  business.Summary{InvoicedMinor: 12345, PaidMinor: 1000, ReceivedMinor: 2000, OutstandingMinor: 11345, InvoiceCount: 1},
	}
}

func assistantCall(id, name, arguments string) openrouter.Response {
	return openrouter.Response{Message: openrouter.Message{Role: "assistant", ToolCalls: []openrouter.ToolCall{{
		ID: id, Type: "function", Function: openrouter.ToolFunction{Name: name, Arguments: arguments},
	}}}}
}

func TestAssistantProjectsOnlyAllowedFieldsAndUsesCanonicalInvoiceTemplate(t *testing.T) {
	workspace := assistantFixture()
	var reads [][3]string
	var requests []openrouter.Request
	a := Assistant{
		workspace: func(_ context.Context, owner, period, party string) (business.Workspace, error) {
			reads = append(reads, [3]string{owner, period, party})
			return workspace, nil
		},
		complete: func(_ context.Context, request openrouter.Request) (openrouter.Response, error) {
			requests = append(requests, request)
			switch len(requests) {
			case 1:
				return assistantCall("parties", "get_business_catalog", `{"query":"альфа"}`), nil
			case 2:
				response := assistantCall("templates", "get_business_catalog", `{"counterparty_id":"alpha"}`)
				balance := assistantCall("totals", "get_monthly_balance", `{"counterparty_id":"alpha","period":"2026-10"}`)
				response.Message.ToolCalls = append(response.Message.ToolCalls, balance.Message.ToolCalls...)
				return response, nil
			case 3:
				return assistantCall("draft", "prepare_document_draft", `{"kind":"invoice","counterparty_id":"alpha","template_id":"rent","period":"2026-10","issue_date":"2026-10-01"}`), nil
			default:
				t.Fatal("unexpected model call")
				return openrouter.Response{}, nil
			}
		},
	}
	history := []openrouter.Message{
		{Role: "system", Content: "fixture-private-system"},
		{Role: "tool", Content: "fixture-private-history"},
		{Role: "user", Content: "Плательщик Альфа"},
	}
	result, err := a.Answer(context.Background(), "owner-a", history, "Подготовь счёт за октябрь 2026 от 1 октября.")
	if err != nil || result.Draft == nil || result.Draft.InvoiceRequest == nil {
		t.Fatalf("draft = %#v, err = %v", result, err)
	}
	draft := result.Draft
	invoice := draft.InvoiceRequest
	template := workspace.Counterparties[0].Templates[0]
	if draft.Kind != "invoice" || draft.CounterpartyName != "Альфа" || draft.TemplateLabel != "Аренда" ||
		invoice.CounterpartyID != "alpha" || invoice.TemplateID != "rent" || invoice.Period != "2026-10" ||
		invoice.IssueDate != "2026-10-01" || invoice.Provider != "local" || invoice.Basis == nil ||
		*invoice.Basis != template.Basis || !reflect.DeepEqual(invoice.Items, template.Items) {
		t.Fatalf("unexpected draft %#v and invoice %#v", draft, invoice)
	}
	invoice.Items[0].Description = "changed draft"
	if workspace.Counterparties[0].Templates[0].Items[0].Description == "changed draft" {
		t.Fatal("draft shares template items with workspace")
	}
	if result.Reply != "Счёт за 10.2026 · 123,45\u00a0₽\nАльфа · Аренда\nДата счёта 01.10.2026" {
		t.Fatalf("reply = %q", result.Reply)
	}
	wantReads := [][3]string{{"owner-a", "", ""}, {"owner-a", "", ""}, {"owner-a", "2026-10", "alpha"}, {"owner-a", "", ""}}
	if !reflect.DeepEqual(reads, wantReads) {
		t.Fatalf("workspace scope = %v, want %v", reads, wantReads)
	}
	for _, request := range requests {
		raw, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "fixture-private-") || strings.Contains(string(raw), "owner-a") {
			t.Fatal("private data entered a model request")
		}
		if request.Model != "openai/gpt-6.1-sol" || len(request.Tools) != 3 || request.ToolChoice != "auto" {
			t.Fatalf("model config = %q, tools = %d, tool choice = %v", request.Model, len(request.Tools), request.ToolChoice)
		}
	}
	last := requests[2].Messages
	if m := last[len(last)-2]; m.Role != "tool" || m.ToolCallID != "templates" || m.Content != `{"choices":[{"id":"rent","name":"Аренда"}]}` {
		t.Fatalf("template projection = %#v", m)
	}
	if m := last[len(last)-1]; m.Role != "tool" || m.ToolCallID != "totals" || !strings.Contains(m.Content.(string), `"paidMinor":1000`) {
		t.Fatalf("monthly balance projection = %#v", m)
	}
}

func TestAssistantDraftValidation(t *testing.T) {
	for _, test := range []struct {
		name, function, arguments, problem, kind, replyFragment string
	}{
		{"mutation unavailable", "create_invoice", `{}`, "Инструмент недоступен", "", ""},
		{"owner override unavailable", "prepare_document_draft", `{"kind":"reconciliation","counterparty_id":"alpha","from":"2026-09-01","to":"2026-09-30","owner":"other"}`, "Неверные параметры черновика", "", ""},
		{"party missing", "prepare_document_draft", `{"kind":"invoice","template_id":"rent","period":"2026-10"}`, "Уточните плательщика", "", ""},
		{"month missing", "prepare_document_draft", `{"kind":"invoice","counterparty_id":"alpha","template_id":"rent"}`, "Уточните месяц и год", "", ""},
		{"foreign template", "prepare_document_draft", `{"kind":"invoice","counterparty_id":"alpha","template_id":"other","period":"2026-10"}`, "нет такого шаблона", "", ""},
		{"redeliver current invoice", "prepare_document_draft", `{"kind":"invoice","counterparty_id":"alpha","template_id":"rent","period":"2026-09"}`, "", "invoice", "Готовый счёт №7 за 09.2026\nАльфа · Аренда"},
		{"act requires invoice", "prepare_document_draft", `{"kind":"act","counterparty_id":"alpha","template_id":"rent","period":"2026-10"}`, "нужен действующий счёт", "", ""},
		{"act from invoice", "prepare_document_draft", `{"kind":"act","counterparty_id":"alpha","template_id":"rent","period":"2026-09"}`, "", "act", "Акт услуг за 09.2026\nБез номера и подписи\nАльфа · Аренда\nСчёт №7"},
		{"contract records intent", "prepare_document_draft", `{"kind":"contract","counterparty_id":"alpha","template_id":"rent","period":"2026-09"}`, "", "contract", "PDF договора пока недоступен"},
		{"reconciliation date invalid", "prepare_document_draft", `{"kind":"reconciliation","counterparty_id":"alpha","from":"2026-02-29","to":"2026-09-30"}`, "начальную и конечную даты", "", ""},
		{"reconciliation reversed", "prepare_document_draft", `{"kind":"reconciliation","counterparty_id":"alpha","from":"2026-10-01","to":"2026-09-30"}`, "начальную и конечную даты", "", ""},
		{"reconciliation valid", "prepare_document_draft", `{"kind":"reconciliation","counterparty_id":"alpha","from":"2026-09-01","to":"2026-09-30"}`, "", "reconciliation", "01.09.2026 — 30.09.2026 включительно"},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			a := Assistant{
				workspace: func(_ context.Context, owner, _, _ string) (business.Workspace, error) {
					if owner != "owner-a" {
						t.Fatalf("workspace called for %q", owner)
					}
					return assistantFixture(), nil
				},
				complete: func(_ context.Context, request openrouter.Request) (openrouter.Response, error) {
					calls++
					if calls == 1 {
						return assistantCall("test", test.function, test.arguments), nil
					}
					message := request.Messages[len(request.Messages)-1]
					if calls != 2 || test.problem == "" || message.Role != "tool" || message.ToolCallID != "test" ||
						!strings.Contains(message.Content.(string), test.problem) {
						t.Fatalf("unexpected clarification input %#v", message)
					}
					return openrouter.Response{Message: openrouter.Message{Role: "assistant", Content: "Уточните параметры."}}, nil
				},
			}
			result, err := a.Answer(context.Background(), "owner-a", nil, "Подготовь документ для Альфы.")
			if err != nil {
				t.Fatal(err)
			}
			if test.kind == "" {
				if result.Draft != nil || calls != 2 || result.Reply != "Уточните параметры." {
					t.Fatalf("unexpected result = %#v, model calls = %d", result, calls)
				}
				return
			}
			if result.Draft == nil || result.Draft.Kind != test.kind || calls != 1 ||
				!strings.Contains(result.Reply, test.replyFragment) {
				t.Fatalf("unexpected result = %#v, model calls = %d", result, calls)
			}
			if test.kind == "invoice" {
				locator := result.Draft.InvoiceRequest
				if result.Draft.ExistingInvoiceID != "fixture-private-invoice" || locator == nil || locator.CounterpartyID != "alpha" ||
					locator.TemplateID != "rent" || locator.Period != "2026-09" || locator.IssueDate != "" || len(locator.Items) != 0 {
					t.Fatalf("existing invoice draft = %#v", result.Draft)
				}
			} else if result.Draft.InvoiceRequest != nil {
				t.Fatalf("unexpected invoice request for %s", test.kind)
			}
			if test.kind == "reconciliation" && (result.Draft.From != "2026-09-01" || result.Draft.To != "2026-09-30" || result.Draft.TemplateID != "") {
				t.Fatalf("reconciliation draft = %#v", result.Draft)
			}
		})
	}
}

func TestResolveActDraftUsesSavedMonthlyPDF(t *testing.T) {
	args := draftArgs{Kind: "act", CounterpartyID: "alpha", TemplateID: "rent", Period: "2026-11"}
	for _, test := range []struct {
		name   string
		change func(*business.Invoice)
		want   bool
	}{
		{"covered month", nil, true},
		{"another month", func(i *business.Invoice) { i.Documents[0].ActPeriod = "2026-10" }, false},
		{"outside service dates", func(i *business.Invoice) { i.PeriodEnd = "2026-11-29" }, false},
		{"archived invoice", func(i *business.Invoice) { i.IsCurrent = false }, false},
		{"unconfirmed invoice", func(i *business.Invoice) { i.ProviderState = "pending" }, false},
		{"another contract", func(i *business.Invoice) { i.TemplateID = "other" }, false},
		{"no saved PDF", func(i *business.Invoice) {
			i.Documents[0].MIMEType = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
		}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			workspace := assistantFixture()
			invoice := &workspace.Invoices[0].Invoice
			invoice.Provider, invoice.ProviderState = "local", "imported"
			invoice.PeriodStart, invoice.PeriodEnd = "2026-09-01", "2026-11-30"
			invoice.Documents = []business.Document{{ID: "monthly-act", Kind: "act", MIMEType: "application/pdf", ActPeriod: "2026-11"}}
			if test.change != nil {
				test.change(invoice)
			}
			draft, problem := resolveDraft(workspace, args, "2026-12-01")
			if test.want {
				if draft == nil || draft.Kind != "act" || draft.Period != args.Period || draft.InvoiceRequest != nil || problem != "" {
					t.Fatalf("draft = %+v, problem = %q", draft, problem)
				}
				if got := draft.reply(); got != "Сохранённый акт услуг за 11.2026\nАльфа · Аренда\nСчёт №7 · 01.09.2026 — 30.11.2026" {
					t.Fatalf("monthly act and original service period = %q", got)
				}
			} else if draft != nil || problem == "" {
				t.Fatalf("expected a rejected draft, got %+v and %q", draft, problem)
			}
		})
	}
}

func TestDraftBindsOnlyOneContractAndReusesCoveredMonth(t *testing.T) {
	workspace := assistantFixture()
	party := &workspace.Counterparties[0]
	args := draftArgs{Kind: "invoice", CounterpartyID: party.ID, Period: "2026-11"}
	const today = "2026-12-01"
	draft, problem := resolveDraft(workspace, args, today)
	if problem != "" || draft == nil || draft.InvoiceRequest.ConfirmedTemplateLabel != "Аренда" {
		t.Fatalf("sole template was not bound: %q", problem)
	}
	party.Templates = append(party.Templates, business.InvoiceTemplate{ID: "shop", Label: "Магазин"})
	if draft, _ := resolveDraft(workspace, args, today); draft != nil {
		t.Fatal("ambiguous contract was selected silently")
	}
	args.TemplateID = "rent"
	party.Inactive = true
	if draft, _ := resolveDraft(workspace, args, today); draft != nil {
		t.Fatal("inactive payer was offered a new charge")
	}
	invoice := &workspace.Invoices[0]
	invoice.PeriodEnd = "2026-11-30"
	draft, problem = resolveDraft(workspace, args, today)
	if problem != "" || draft == nil || draft.ExistingInvoiceID != invoice.ID || len(draft.InvoiceRequest.Items) != 0 ||
		!strings.Contains(draft.reply(), "01.09.2026 — 30.11.2026") {
		t.Fatalf("cumulative original should be returned without a new charge: %+v, %q", draft, problem)
	}
	party.Inactive = false
	invoice.ProviderState = "pending"
	if draft, _ := resolveDraft(workspace, args, today); draft != nil {
		t.Fatal("uncertain issuance must not permit delivery or another invoice")
	}
	invoice.ProviderState = "imported"
	args.Kind, args.Period = "act", invoice.Period
	if draft, _ := resolveDraft(workspace, args, today); draft != nil {
		t.Fatal("a cumulative invoice must not generate a monthly act for the full sum")
	}
}

func TestAssistantGroupScopeAndPrivateCatalog(t *testing.T) {
	workspace := reconciliationGroupWorkspace()
	group := &workspace.TenantGroups[0]
	group.Email = "private@example.invalid"
	for query, want := range map[catalogArgs]string{
		{Query: "орби"}:            `{"choices":[{"id":"group:orbit-test","name":"Орбита","group":true}]}`,
		{CounterpartyID: group.ID}: `{"choices":[{"id":"alpha","name":"Альфа"},{"id":"beta","name":"Бета"}]}`,
	} {
		got, err := json.Marshal(catalogPageFor(workspace, query))
		if err != nil || string(got) != want {
			t.Fatalf("catalog: %s, %v", got, err)
		}
	}
	args := draftArgs{Kind: "invoice", CounterpartyID: group.ID, TemplateID: "rent", Period: "2026-10"}
	if draft, _ := resolveDraft(workspace, args, "2026-11-01"); draft != nil {
		t.Fatal("a group cannot issue an invoice")
	}
	for _, changed := range []bool{false, true} {
		service := &reconciliationMenuService{workspace: reconciliationGroupWorkspace()}
		sender := &reconciliationMenuSender{t: t}
		a := &Assistant{workspace: service.Workspace, complete: func(context.Context, openrouter.Request) (openrouter.Response, error) {
			return assistantCall("draft", "prepare_document_draft", `{"kind":"reconciliation","counterparty_id":"group:orbit-test","from":"2026-10-01","to":"2026-10-31"}`), nil
		}}
		bot := NewTelegram("workspace-owner", 42, func(context.Context) bool { return true }, sender, service, a)
		dispatchReconciliationMenu(t, bot, "Сверка по всей группе Орбита за октябрь 2026", false, 1)
		if sender.pdfs != 0 || !strings.Contains(sender.messages[0].text, "Все договоры · Орбита") {
			t.Fatal("missing explicit group scope before confirmation")
		}
		if changed {
			service.workspace.TenantGroups[0].CounterpartyIDs[1] = "gamma"
		}
		pressReconciliationMenu(t, bot, sender, "Сформировать PDF")
		if changed {
			last := sender.messages[len(sender.messages)-1]
			if sender.pdfs != 0 || len(service.generated) != 0 || last.id != sender.messages[0].id || !strings.Contains(last.text, "Состав группы изменился") {
				t.Fatal("changed group was not rejected")
			}
		} else if sender.pdfs != 1 || len(service.generated) != 1 || service.generated[0][1] != group.ID {
			t.Fatal("confirmed group did not use the shared reconciliation generator")
		}
	}
}

func TestOriginalActAndInvoiceRemainAvailableForTheirOwnPeriod(t *testing.T) {
	for _, span := range [][2]string{{"2026-09-15", "2026-09-30"}, {"2026-09-01", "2026-11-30"}} {
		workspace := assistantFixture()
		invoice := &workspace.Invoices[0]
		invoice.PeriodStart, invoice.PeriodEnd = span[0], span[1]
		invoice.Documents = append(invoice.Documents, business.Document{ID: "original-act", Kind: "act", MIMEType: "application/pdf"})
		for _, kind := range []string{"invoice", "act"} {
			draft, problem := resolveDraft(workspace, draftArgs{Kind: kind, CounterpartyID: "alpha", TemplateID: "rent", Period: invoice.Period}, "2026-12-01")
			if problem != "" || draft == nil || draft.ExistingInvoiceID != invoice.ID || kind == "act" && !draft.ExistingAct ||
				!strings.Contains(draft.reply(), displayDate(span[0])+" — "+displayDate(span[1])) {
				t.Fatalf("missing original %s for %v: %+v, %q", kind, span, draft, problem)
			}
		}
	}
}
