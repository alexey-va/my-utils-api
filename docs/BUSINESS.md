# Business workspace contract

The private `/business` tab manages this owner's rental invoices and incoming
payments. Every HTTP route below is under `/api/admin/business`, protected by
the existing ready-ADMIN middleware and scoped to the authenticated user ID.
Documents and bank credentials must never be public assets or Git fixtures.

## Data and accounting

All money is integer kopecks (`...Minor`), currency RUB. Dates are `YYYY-MM-DD`,
periods `YYYY-MM`, timestamps RFC3339. Quantities are decimal strings. Backend
calculates line amounts and totals using exact decimal arithmetic with half-up
rounding. Client totals are previews; server values are authoritative.

One invoice and its service act represent ONE receivable. Only `isCurrent=true`
invoices contribute to totals. Archived/replaced versions remain downloadable.
`templateId` distinguishes multiple contracts billed to one payer in a month.
Two current invoices for the same payer and contract cannot cover overlapping
service dates. An issued cumulative invoice can be current when its monthly
alternatives are archived. Creating an invoice never sends it to the payer.

An owner can group legal payers under one tenant name and shared email.
Invoices, contracts, bank matching and allocations keep their original legal
payer IDs. Group membership applies to past and future records. The register
counts the group as one tenant and can show the combined or individual ledger.

The previous-month document check uses the Moscow calendar and the service
month, regardless of the current register filter. Current confirmed invoices
contribute each typed attachment separately. An act's optional `actPeriod`
identifies one service month in `YYYY-MM` format. This month must fall entirely
within the invoice's service dates. An act without `actPeriod` counts in the
invoice's own `period`. An inactive counterparty is exempt. Re-importing
billing data preserves the owner's activity choice.

Payments are bank credits, deduplicated by account + provider transaction ID.
Their stable ID is `tochka-` plus the full lowercase SHA-256 hex digest of
`accountId + "\0" + transactionId` (fall back to paymentId only when transactionId
is absent). Private initial imports use the same identity as later bank sync.
An allocation applies an amount from one payment to one current invoice. Its
amount cannot exceed either remainder. Allocations, not coincident equal
monthly sums, establish invoice payment. Several payments may close one invoice,
and one payment may close several invoices. Automatic matching uses the exact
payer INN and a formal invoice-number/date reference. It closes the referenced
invoice first, then existing later invoices for the same template/contract.
Archived cumulative invoices can establish the intended period without adding
another charge: fund only a contiguous known monthly prefix of that range.
Never skip unknown old obligations or guess between conflicting ranges.
An explicit reference can pay a uniquely identified current cumulative invoice
directly. Its archived alternatives for the same contract do not add charges.

Own-account credits with the seller's exact nonempty INN remain in raw bank
history for deduplication but never appear as rental receipts or allocations.
Confirmed past-period references are historical cash, not current advances.
An earlier receipt without a known current reference is explicitly outside the
accounting period; this does not claim that older invoices were reconciled.
Unknown current receipts remain reviewable. Recognized surplus is an advance
after reserving each eligible invoice remainder once across all payments.
Advances stay separate from receivables; do not net them across contracts.

The owner's explicit accounting baseline takes precedence over a document's
apparent payment period. Persist `historicalPaymentIds` as an owner-scoped set
of reviewed stable bank-credit IDs. Such credits remain historical cash and
cannot fund current invoices or create an advance, even when their descriptions
refer to overlapping archived invoices. Validate that each ID exists and has no
current allocations before marking it. This is per payment, never a blanket
rule that makes the payer's future receipts historical.

Automatic matching processes only new bank credits, so repeated sync cannot
restore a reversed allocation. Corrections to already imported credits must be
explicit and idempotent. Manual allocation and reversal remain available.

## Persistence and files

Use one typed workspace JSONB snapshot per authenticated owner and a separate
owner-scoped bytea document table. Mutations lock the workspace row in a SQL
transaction; file metadata and referenced content are validated. This is a
small personal ledger (hundreds of documents), not a general accounting engine.
Keep a `ponytail:` ceiling comment and a normalized-table upgrade point.

New local invoices are immutable downloadable A4 PDFs with Cyrillic support,
seller and buyer requisites, basis, items, dates, number and VAT label. A real
PDF library is appropriate; do not hand-roll PDF syntax. Historical original
PDF/DOCX/XLSX are preserved. No new facsimile signature is added by the service.

The optional bank token is AES-GCM encrypted at rest with a domain-separated
key derived from the existing high-entropy JWT secret, and owner-specific AAD.
Only connected/error metadata is returned. Tokens never enter logs, URLs or UI
storage. An owner-authorized connection uses the existing validated Connect
operation and persists the encrypted credential for future refreshes. Imported
documents/payments also remain available when a connection is disconnected.

## Shared JSON shapes

Use these camelCase names in Go DTOs and frontend types. Arrays are `[]`, not null.

```ts
type Contact = { email: string; note: string; confirmed: boolean };
type LineItem = { description: string; quantity: string; unit: string;
  priceMinor: number; amountMinor: number };
type InvoiceTemplate = { id: string; label: string; basis: string; items: LineItem[] };
type Seller = { name: string; inn: string; address: string; bankName: string;
  bankBik: string; bankAccount: string; bankCorrespondentAccount: string };
type Counterparty = { id: string; name: string; entityType: 'company'|'ip'|'person';
  inn: string; address: string; inactive: boolean; contacts: Contact[]; templates: InvoiceTemplate[] };
type TenantGroup = { id: string; name: string; email: string; counterpartyIds: string[] };
type Document = { id: string; kind: 'invoice'|'act'|'other'; filename: string;
  mimeType: string; size: number; sha256: string; actPeriod?: string };
type Invoice = { id: string; counterpartyId: string; templateId: string;
  number: string; issueDate: string; dueDate: string; period: string;
  periodStart: string; periodEnd: string; basis: string; items: LineItem[];
  amountMinor: number; currency: 'RUB'; vat: string;
  isCurrent: boolean; revision: number; source: string; provider: 'local'|'tochka';
  providerState: string; bankDocumentId: string; documents: Document[];
  createdAt: string };
type Allocation = { id: string; invoiceId: string; paymentId: string;
  amountMinor: number; automatic: boolean };
type Payment = { id: string; date: string; amountMinor: number; currency: 'RUB';
  counterpartyId: string; counterpartyName: string; payerInn: string;
  description: string; accountLabel: string; source: string };
type Bank = { connected: boolean; lastSyncedAt: string; coverageStart: string;
  coverageEnd: string; accountCount: number; error: string };
type InvoiceNotification = { sentAt: string; channel: 'email'|'max'|'whatsapp'|'other'; recipient: string };
type InvoiceView = Invoice & { paidMinor: number; outstandingMinor: number;
  status: 'paid'|'partial'|'unmatched'|'unreviewed'|'archived'; allocations: Allocation[];
  notification?: InvoiceNotification };
type PaymentView = Payment & { allocatedMinor: number; unallocatedMinor: number;
  advanceMinor: number; classification: 'rental'|'historical'|'outside_period'|'unclassified';
  allocations: Allocation[]; historicalInvoiceId?: string };
type CounterpartyView = Counterparty & { previousPeriodDocuments: { invoice: boolean; act: boolean };
  invoicedMinor: number; paidMinor: number;
  outstandingMinor: number; receivedMinor: number; advanceMinor: number; invoiceCount: number;
  unreviewedCount: number; lastPaymentAt: string };
type Summary = { invoicedMinor: number; paidMinor: number; outstandingMinor: number;
  receivedMinor: number; historicalReceivedMinor: number; unallocatedMinor: number;
  advanceMinor: number; invoiceCount: number;
  counterpartyCount: number; paidInvoiceCount: number; partialInvoiceCount: number;
  unreviewedInvoiceCount: number; reconciliationComplete: boolean };
type Workspace = { seller: Seller; tenantGroups: TenantGroup[]; counterparties: CounterpartyView[];
  invoices: InvoiceView[]; payments: PaymentView[]; summary: Summary;
  bank: Bank; previousPeriod: string; periods: string[]; accountingPeriods: string[]; nextInvoiceNumber: string };
```

`paidMinor` is allocated to the selected invoice period, regardless of payment
date. `receivedMinor` is current-ledger external credits posted during the
selected calendar period. Exclude internal, historical and outside-period
credits, including the owner's reviewed pre-ledger baseline. For `all`, use the
calendar months of all current invoices in
`accountingPeriods`, independently of a payer filter. `periods` also includes
archived document months for history browsing. `historicalReceivedMinor` is
separate excluded historical cash in those dates, not part of `receivedMinor`.
The payer's `lastPaymentAt` also ignores historical/outside/internal credits.
Cash, invoice payments
and advances must not be presented as interchangeable. `outstandingMinor` is the
unallocated invoice remainder, not automatically confirmed overdue debt.

`unallocatedMinor` includes recognized advances but excludes internal,
historical and outside-period receipts. Always `0 <= advanceMinor <=
unallocatedMinor`; the amount requiring review is their difference. The UI
labels advances separately and never offers historical/outside cash as an
unreviewed current receipt. Reconciliation can be complete with an advance when
coverage is adequate and no unresolved cash remains; this is independent of
whether every invoice has been paid. The initial UI scope is all accounting
periods, with monthly filtering as an explicit visible choice.
Advance totals consider all current accounting periods even in a monthly view;
an optional payer filter still applies. Monthly captions must distinguish this
global credit from month-scoped charges, invoice payments and calendar receipts.
The receipt ledger shows all external receipts, with history and amounts needing
review visible by default. Historical receipts may reference an archived invoice
when payer, invoice number and date, and total credited amount identify a unique
original. The reference does not create a current allocation.

`unreviewed` means no usable statement coverage yet. `unmatched` means coverage
exists but no allocated payment was found; it does not claim legally overdue
debt. `archived` never contributes to headline totals. Payer history can include
archived rows while keeping them visibly distinct.

## HTTP endpoints

* `GET /?period=YYYY-MM|all&counterpartyId=...` -> `Workspace` (query filters
  invoice period and optionally a legal payer or tenant group; omitted period means all). Return all
  payer metadata for create controls; summaries include only the selected scope.
* `PUT /counterparties/{counterpartyID}/status` body `{inactive: boolean}` ->
  204. Existing counterparties default to active. The status change affects
  the document check. Historical balances and documents remain accessible.
* `POST /invoices` -> 201 `InvoiceView`. Body `{ counterpartyId, templateId,
  period, issueDate, dueDate?, number?, basis?, items, provider }`. Default provider
  local. Number may be empty for atomic next-number allocation. Reject person
  for Tochka. Local invoice creation works without bank connection. Store local
  bank-create intent BEFORE the external call; never retry an uncertain bank
  write automatically. An uncertain result blocks duplicate creation and is
  visible as `providerState='unknown'`, pending review.
* `PUT /invoices/{invoiceID}/notification` body `{channel,recipient?,sentAt?}` ->
  204. Record a notification the owner has already sent. The optional `sentAt`
  uses RFC3339, defaults to the server clock and is returned in UTC. Repeating
  the same channel and recipient with no timestamp preserves the recorded time.
  Email requires a single bare email address. Other channels accept a contact
  label or an empty recipient.
  `DELETE /invoices/{invoiceID}/notification` -> 204 clears the record. The
  mark belongs to the exact invoice ID and survives re-import. Both operations
  only update the owner's register.
* `GET /files/{id}` -> authenticated attachment with correct MIME and safe
  Content-Disposition. No public/raw filesystem paths.
* `GET /reconciliation?counterpartyId=...&from=YYYY-MM-DD&to=YYYY-MM-DD`
  downloads a private PDF for the inclusive dates. A legal payer ID selects
  one act. A tenant group ID selects a consolidated balance table followed by
  an individual act for each payer, with separate details and signature lines.
* `POST /allocations` body `{invoiceId,paymentId,amountMinor}` -> 201 allocation;
  `DELETE /allocations/{id}` -> 204. Return workspace after re-fetch.
* `POST /bank/connect` body `{token}` -> `Bank`. Validate with account read,
  encrypt and persist, clear request token from response. `DELETE /bank/connect`
  -> 204 removes only stored connection, preserving imported payments/history.
* `POST /bank/sync` body `{from,to}` -> `Bank` after bounded synchronous statement
  retrieval for all accessible RUB accounts. Repeat is idempotent. Failed or
  partial retrieval must not mark complete coverage. Never call outgoing payment
  APIs. No automatic background schedule is created.
* `POST /import` -> `{counterpartyCount,invoiceCount,paymentCount,documentCount}`.
  Protected bounded JSON body `{seller?,counterparties?,invoices?,payments?,bank?,
  historicalPaymentIds?,tenantGroups?,
  documents:[{id,filename,mimeType,dataBase64}]}`. Idempotent merge by stable IDs;
  do not erase existing payments, allocations or bank token. Recompute document
  hashes/size and all money totals; validate every reference. This endpoint is
  for initial private archive import, not a public uploader.
  Specify `actPeriod` on a `kind: 'act'` reference in `invoices[].documents`
  for a monthly act attached to a cumulative invoice. To update a current
  confirmed invoice, submit its existing fields and document references in
  their stored order. You can fill an unset period on an imported act or append
  a monthly act whose file has no attachment in the workspace. An explicit act
  month binds its file to one attachment. Include the same period when repeating
  an import.
  A standalone `{historicalPaymentIds:[...]}` reviews existing credits without
  replacing their raw bank data, invoices, allocations or the bank connection.
  A standalone `{tenantGroups:[...]}` creates or updates memberships by group ID.
  Each `group:` ID has a nonempty suffix. Members are existing legal payers in
  this workspace, and each payer can belong to one group. An import that omits
  a group preserves its membership and shared email.

Errors: `{message:string}` with 400 validation, 404 owner-scoped unknown ID,
409 duplicates/allocation conflicts, 413 limits, 502 uncertain bank failure and 503 bank
not configured. Never echo token or upstream private response bodies.
An explicit rejected bank invoice is a safe 400 error; its archived intent does
not prevent creating a local PDF. An uncertain bank write remains blocked for
review rather than being retried.

Read-only bank access first uses the native REST API. When the token is refused
with 401/403, use the official fixed-host MCP endpoint for account/statement
reads. LLM keys can expose these reads without native invoice permissions. The
MCP path never calls invoice creation or outgoing-payment tools; a local PDF
remains available when bank invoice creation is unavailable.
Statement generation is asynchronous at the bank. Initialize reports for all
accessible accounts before polling, within the single 90-second read budget.
An unfinished report leaves the previous coverage unchanged.

## Source/import contract

The private export is NOT committed. It imports canonical monthly invoices
without charging separately for their service acts. Append-only archive
packets include revisions and overlapping cumulative bills. Keep their unique
invoice/act files available as historical invoice records with
`isCurrent=false`; do not add cumulative overlaps as debt.
Exclude handover acts from recurring receivables. Reuse identical file bytes
by SHA while keeping source provenance in history. No contracts, passports,
registry snapshots, standalone signatures, or token files are imported.

## Verification

Focused tests must cover owner isolation/admin routes, integer rounding,
duplicate/current invoice rejection, historical versions excluded from totals,
idempotent transaction import, partial/multiple allocation limits and reversal,
unknown payment coverage, PDF Cyrillic output, token redaction/encryption, and
bank-write uncertain-result retry refusal. Bank tests use an injected HTTP
fake; no tests call real bank services. Run both repository gates and browser
flows at desktop, tablet and phone before publication.

## Private Telegram business bot

The business bot uses a separate token and accepts messages only from the
configured user's direct chat. It resolves the configured workspace owner
against the existing ready-ADMIN policy. Set these in the deployment secret
profile to enable it:

- `BUSINESS_TELEGRAM_BOT_TOKEN` for the dedicated bot.
- `BUSINESS_TELEGRAM_USER_ID` for the owner's Telegram numeric user ID.
- `BUSINESS_WORKSPACE_OWNER_ID` for the existing business workspace owner UUID.

In the bot, `/start` and `/menu` open the menu. The balance button reads the
all-period ledger directly. It shows the invoice remainder, with separate
buttons for grouped tenant balances and the breakdown of charges, payments,
advances and receipts requiring review. Each tap refreshes the same card.
The invoice, service act and contract buttons ask their first question
without a model call. The next typed reply retains the selected intent.
Reads and free-text answers show a temporary status only after 400 ms.
Document confirmation immediately replaces its keyboard with progress.
The result edits that same card, while a delivered PDF keeps its own
protected message. A Gmail request updates the caption on that PDF,
preserving review notes and restoring the draft button only on a known
failure before creation. Display failures never trigger a second write.
Protected messages escape untrusted names, amounts and model output before
applying limited Telegram formatting. The reconciliation picker
also works without a model. Free-text requests use `openai/gpt-6.1-sol` with
an allowlisted projection of the ledger. A group can be selected for balances
and reconciliation. Billing requires one legal payer and one contract.

The bot asks for missing parameters, then offers a one-use confirmation.
It rechecks the template label, basis, line items and activity under the
workspace lock before issuing a new invoice. A month covered by an issued
cumulative invoice retrieves that original. A service act uses the confirmed
invoice ID and adds no charge. An explicit monthly PDF wins over a saved
invoice-period act. Without a monthly attachment, the bot never turns a
multi-month total into a new monthly act. For a single month it can store
an unsigned, unnumbered service act and labels the file accordingly.

Both reconciliation paths use the same PDF as the private download route.
The inclusive statement shows date, operation, debit and credit, from opening
to closing balance, then the signature fields. Charges use confirmed current
invoices and their service dates. Each allocated receipt appears once per
payer, labelled from the bank's invoice reference when unambiguous. Allocation
targets never replace the bank reference. Only a shared contract belongs in
the heading. Coverage warnings and excluded amounts go to the owner's
protected Telegram caption. No review notes appear in the PDF.
Lease contract intake is available for discussion; generation requires an
approved template. PDFs and financial messages are sent only to the owner's
private chat using Telegram's protected content flag.

A newly enabled bot establishes a baseline without sending old transactions.
It checks for new bank-confirmed external Tochka credits through today's
Moscow date, attempts a bank refresh every 30
minutes, and sends the weekly open-invoice report on Monday at 10:00 Moscow
time. Redis stores delivery checkpoints. A lost delivery acknowledgement can
cause a retry. The bot can deliver direct messages once the owner opens it and
presses Start. Manual sync establishes a new bank coverage scope; background
refresh extends coverage only when the accessible accounts match the stored
scope.

### Gmail drafts

The server runs the official Google Workspace CLI with a dedicated profile.
The host release script mounts `/usr/local/bin/gwscli` read-only and the private
`/srv/my-utils-vds/runtime/business-gmail` directory as `/var/lib/business-gmail`
when both exist. Keep that directory private to the API's UID 10001, mode 0700.
Use the owner's intended Gmail account for the one-time CLI sign-in. The CLI
profile is the mailbox identity. Keep it separate from operator accounts.
Request only `gmail create_draft`, `gmail get_draft` and `gmail list_drafts`
at login. Google bundles these under broader compose and read permissions.
The bot invokes only those three commands. No OAuth values belong in the
image, repository, environment of the API, or diagnostic output.

The private owner can choose **Черновик Gmail** on a delivered PDF. Up to
eight one-use buttons survive for 15 minutes or until the process restarts.
They retain the exact PDF in memory. The owner action checks the approved
group address or a single confirmed payer contact and revalidates the
invoice/act or the rendered statement's data. It creates a separate draft
with a plain-text template and one PDF. A short suffix distinguishes
attachment revisions, including two same-month acts from different contracts.
Oversized CLI arguments and unresolved contacts leave the protected PDF
available for manual use. No copy recipients or bank connection are required.

The CLI checks matching drafts before writing, then reads the saved draft.
If Gmail omits the attachment list it checks both the draft ID and message
ID using recipient and filename filters. Review edited drafts in Gmail. An
uncertain write is never repeated automatically. This path does not send,
replace or delete mail, change the ledger, or record an invoice notification.

## Operator reconciliation from a terminal

An operator with existing access to the production API container can reconcile
without an interactive web session. The command uses the single ready
administrator and bank connection configured on the server.

    ssh utils-yc 'sudo -n docker exec myutils-api-vds /app/my-utils-api business-reconcile --sync'

Without `--sync` the command reads the stored statement and checks its freshness
against the current Moscow date. With `--sync` it imports booked credits via
Tochka and extends coverage for the existing account scope. Use `--sync --from\nYYYY-MM-DD` to explicitly replace the scope and coverage window, for example\nafter changing the connected bank accounts. A failed refresh
or an out-of-date statement returns a non-zero status. Use `--json` to include
all imported bank credits, invoice references and service dates without account
requisites.

## Уведомления My Utils о поступлениях

Web Push доступен владельцу `BUSINESS_WORKSPACE_OWNER_ID` после настройки
`BUSINESS_PUSH_VAPID_PRIVATE_KEY`. Это отдельный приватный ключ P-256,
закодированный в base64url без padding. Храните его в серверном окружении и
сохраняйте между выкладками. После смены ключа устройства переподписываются.

Установите My Utils на домашний экран, откройте «Бизнес» и включите уведомления
в строке Точки. Разрешение выдаётся отдельно на каждом устройстве. Сервер шлёт
зашифрованные уведомления только через Apple Web Push и Google FCM. Нажатие
открывает «Бизнес».

Общий цикл сверки пытается обновить подключённую выписку Точки раз в 30 минут.
Уведомления приходят после подтверждения проведённого зачисления в выписке
и применения распределений. Они показывают плательщика, сумму, затронутые
счета и известный остаток. Уже имеющиеся при подписке поступления остаются
в истории. Web Push и Telegram ведут отдельный учёт доставки.
