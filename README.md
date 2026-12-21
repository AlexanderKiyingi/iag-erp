# iag-erp

Enterprise resource planning microservice for the IAG platform — HR (employees, leave, attendance) and operational master data (production orders for MES/production sync).

| Field | Value |
|-------|-------|
| **Port** | `4001` |
| **Gateway prefix** | `/api/v1/erp` |
| **Audience** | `iag.erp` |
| **DB schema** | `erp` |
| **Remote** | [iag-erp](https://github.com/AlexanderKiyingi/iag-erp) |

## Modules

### HR (Phase 1)

| Method | Path | Permission | Description |
|--------|------|------------|-------------|
| GET | `/bootstrap` | `erp.view_hr_overview` | HR dashboard counts + pending leave |
| GET/POST | `/departments` | view/change employee | Department catalogue |
| GET | `/departments/:code` | `erp.view_employee` | Department detail |
| PATCH | `/departments/:code` | `erp.change_employee` | Update department |
| GET/POST | `/employees` | view/change employee | Employee roster (`?search`, `?limit`, `?offset`) |
| GET | `/employees/by-operator/:ref` | `erp.view_employee` | Resolve HR record from production operator ref |
| GET | `/operator-roster` | `erp.view_employee` or an `ERP_SERVICE_CALLERS` service token | Employees with an `operator_ref` (no contact/pay fields), paged — what iag-production projects into its operator registry |
| GET/PATCH | `/employees/:employee_no` | view/change employee | Employee detail |
| GET | `/employees/:employee_no/leave-balance` | `erp.view_leave` | Leave balance by type/year |
| GET | `/leave-types` | `erp.view_leave` | Leave type catalogue |
| GET/POST | `/leave-requests` | view/change leave | Leave workflow (`?status`, pagination) |
| GET | `/leave-requests/:id` | `erp.view_leave` | Leave request detail |
| POST | `/leave-requests/:id/decide` | `erp.approve_leave` | Approve/reject |
| POST | `/leave-requests/:id/cancel` | `erp.change_leave` | Employee self-cancel (pending) |
| GET/POST | `/attendance` | view/change attendance | Daily attendance upsert |
| POST | `/attendance/clock-in` | `erp.change_attendance` | Clock in now (auto `leave` if on approved leave) |
| POST | `/attendance/clock-out` | `erp.change_attendance` | Clock out now |
| GET | `/integrations/status` | `erp.view_hr_overview` | Module/integration summary |

Payroll journal posting remains in **iag-finance**; ERP owns workforce master data and leave/attendance workflow.

### Staff payment details (decision 2026-12-22; migration 037)

Finance pays all staff money but holds no staff bank or mobile-money details; HR keeps them. One set per person at a time (bank, or MTN/Airtel wallet), entered by one person and **confirmed by another** (never the person who entered them, never the payee). A change is a new row: the confirmed set it replaces becomes `superseded` and stays in the history. Every answer shows the account number masked (`****1234`, from the stored last four); only the confirmer's review carries the whole number, with `Cache-Control: no-store`, and each look is recorded in `erp_staff_payee_events`. Only confirmed sets leave HR, to Finance's own service sign-in. Finance **pulls** them (`GET /finance/staff-payees?after=<seq>`), the same channel as staff payables; there is no event, so a number never travels on the shared topic.

| Method | Path | Permission | Description |
|--------|------|------------|-------------|
| GET | `/payee-accounts/status` | any payee permission | `{"sync_enabled": ...}` |
| GET | `/payee-accounts?status=pending` | view, change or confirm | Details by status, masked |
| GET/POST | `/employees/:employee_no/payee-accounts` | `erp.view_payee_accounts` / `erp.change_payee_accounts` | A person's details and history, masked / enter new details (wait for confirmation) |
| GET | `/payee-accounts/:id/review` | `erp.confirm_payee_accounts` | The whole number, to the confirmer only |
| POST | `/payee-accounts/:id/decide` | `erp.confirm_payee_accounts` | `{approve, note, sharedReason?}`; sending back needs a reason; confirming a shared number needs `sharedReason` |
| POST | `/payee-accounts/:id/withdraw` | `erp.change_payee_accounts` or `..._site` (site-scoped) | Take back details still waiting |
| POST | `/payee-accounts/:id/retire` | `erp.change_payee_accounts` | Stop paying to confirmed details (needs a reason) |
| POST | `/payee-accounts/resend` | `erp.confirm_payee_accounts` | The backfill: every confirmed set is offered to Finance again |
| GET | `/finance/staff-payees` | service client `FINANCE_CLIENT_ID` only | What Finance reads; empty with `enabled:false` while the switch is off |

**Casual workers** take the same road (decision 2026-12-22): the person is the casual worker's `worker_no`, with the same rules (enter, a different person confirms, never the payee, history kept, masked). For a big seasonal roster a supervisor or HR officer submits a **batch** for a site (`PYB-2026-0001`: one reference, many entries, all or nothing); one confirmer approves the whole batch, or sends single entries back, in one action. The confirmer may not be the submitter or anybody paid in the batch. The old free-text `mobile_money` on casual records is not trusted: a one-off import turns it into a batch of *pending* details for somebody else to confirm; it never confirms anything.

| Method | Path | Permission | Description |
|--------|------|------------|-------------|
| GET/POST | `/casual-payee-accounts/:worker_no` | view / change or change_site | A casual worker's details and history, masked / enter new details |
| GET | `/payee-batches?status=waiting` | any payee permission | Batches (`waiting`, `decided`, `all`) with counts |
| POST | `/payee-batches` | change or change_site | `{site, note, entries:[{worker_no, method, provider, account_name, account_number, ...}]}`; one bad entry refuses the list and names the worker |
| GET | `/payee-batches/:id` | any payee permission | A batch and its entries, masked |
| GET | `/payee-batches/:id/review` | confirm | Every waiting entry with the whole number, no-store; refused to the submitter and to a payee in it |
| POST | `/payee-batches/:id/decide` | confirm | `{approve, note, sharedReason?, sharedReasons?:[{id, reason}], rejected:[{id, note}]}`: confirm all but the rejected entries, or (`approve:false`) send everything back with a reason |
| POST | `/payee-batches/:id/withdraw` | change or change_site | The submitter takes back what still waits |
| POST | `/payee-batches/import-casual-mobile-money` | change | `{site?}`: one-off; reads the free-text `mobile_money` of working casuals without details into a pending batch; reports what it skipped |

**A number two people hold is flagged, not blocked** (decision 2026-12-22). Entering details whose number matches another person's *pending or confirmed* details (judged on the fingerprint under the current and every previous key, nothing opened) is accepted; the entry shows `shared_number: true`. The confirmer's review (single and batch) adds `shared_with` (name, staff or worker number, kind, status) and `shared_note` ("this number is also held by Name (CW-0007)"), never an id. Confirming a flagged entry needs a non-empty `sharedReason` (`400`-style refusal otherwise, naming the holders); it is stored (`shared_reason`) and written to the payee events as `confirmed_shared_number`. For a batch, `sharedReason` covers every flagged entry and `sharedReasons:[{id, reason}]` gives one its own; one unexplained entry refuses the whole decision, naming it. Retired, superseded, withdrawn and rejected holders do not count; neither does the same person (a casual worker moved to a contract is the same person). A reason sent for a number nobody else holds is ignored.

| Method | Path | Permission | Purpose |
|---|---|---|---|
| GET | `/payee-accounts/shared-numbers` | confirm | Every number held by two or more people with active details: masked last four, holders (name, number, kind, status, ref), each holder's `confirm_reason`. Never a whole number, fingerprint or id |

**Site supervisors.** `erp.change_payee_accounts_site` lets a supervisor enter and withdraw details, and submit batches, **only for casual workers at the sites assigned to them** (site text is compared case-insensitively with the casual worker's `site` and the batch's `site`). Employees carry no site, so a site supervisor can never enter an employee's details, retire details, run the import, or confirm anything. `erp.change_payee_accounts` stays unscoped (central HR) and is the one that assigns sites: `GET /payee-sites`, `GET|PUT /employees/:employee_no/payee-sites` (`{sites:[...]}` replaces the list). The person is identified by staff number, the same way the service identifies who entered details. Each site added or removed is kept in `erp_staff_payee_site_events` with who did it. A supervisor with no sites assigned can enter nothing; a worker with no site recorded is central HR's to enter.

The feed (`GET /finance/staff-payees`) gives every item `payeeKind` = `employee` or `casual`; `employee_no` carries the person's number for both (the `worker_no` for casuals). The single-entry routes (`/payee-accounts/:id/review|decide|withdraw|retire`) work on casual entries too.

**Account numbers are encrypted at rest.** The number (or the wallet's phone) is sealed in the application with AES-256-GCM before it reaches the database; it is stored as `<key id>:<sealed>` in `account_enc`, bound to its row so a copied value does not open elsewhere. Beside it stay the last four digits (`account_last4`, for display) and a keyed fingerprint (`account_hash`, HMAC-SHA256 of the normalised number under a key derived from the same key with HKDF) so "identical details" is judged without opening anything. Bank name, branch, account name, SWIFT and provider stay plain. Finance's feed and the confirmer's review still carry the whole number (decrypted on the way out; Finance encrypts on its side). **With no key the service still starts**, but entering, confirming, reviewing and the feed answer `503` ("payee details can't be stored until the encryption key is set"); nothing is ever stored in the clear. At every boot with a key set the service seals any number still held in the clear (`account_number`, the column of the first form of migration 037, then emptied) and re-seals numbers sealed under the previous key.

| Variable | Default | Meaning |
|----------|---------|---------|
| `STAFF_PAYEE_SYNC_ENABLED` | `false` | Finance may read confirmed details (`/finance/staff-payees`) |
| `STAFF_PAYEE_ENCRYPTION_KEY` | unset | 32 random bytes, base64. Generate with `openssl rand -base64 32`. Unset: payee details are refused with 503 |
| `STAFF_PAYEE_ENCRYPTION_KEY_PREVIOUS` | unset | Only while rotating: the old key, so values sealed under it still open |

Rotate by putting the new key in `STAFF_PAYEE_ENCRYPTION_KEY` and the old in `..._PREVIOUS`, restarting (boot re-seals every row under the new key and logs the counts), then removing `..._PREVIOUS`. Losing the key loses the numbers: keep it in the secrets store, never in the repo, and back it up apart from the database. Dropping the previous key before the restart that re-seals leaves those rows unreadable (boot says how many).

Switch: `STAFF_PAYEE_SYNC_ENABLED` (default `false`). Off, HR can still enter and confirm details; nothing is served to Finance. The four new permissions (`erp.view_payee_accounts`, `erp.change_payee_accounts`, `erp.change_payee_accounts_site`, `erp.confirm_payee_accounts`) must be added to authentication's catalogue and the gateway's service permissions before anyone holds them.

### Production orders

| Method | Path | Description |
|--------|------|-------------|
| GET | `/production-orders` | Pulled by **iag-production** / **iag-mes** ERP sync (`?status`, `?since`, pagination) |
| POST/PATCH | `/production-orders` | Manage orders (`erp.change_production_order`) |
| DELETE | `/production-orders/:po_num` | Remove stale orders |

### Admin / jobs

| Method | Path | Permission | Description |
|--------|------|------------|-------------|
| POST | `/admin/jobs/leave-reconcile` | `erp.admin.read` | Reconcile `active` / `on_leave` from approved leave dates |
| — | `erp-jobs -leave-reconcile` | — | Same job for Compose profile `jobs` |

### Phase C — integrations & events

| Method | Path | Permission | Description |
|--------|------|------------|-------------|
| POST | `/integrations/production-orders/webhook` | `erp.change_production_order` | External ERP push (upsert/delete) |
| GET | `/admin/integrations/calls` | `erp.admin.read` | Integration call audit log |
| GET | `/employees/by-user/:user_id` | `erp.view_employee` | Link to **iag-users** profile |
| GET | `/employees/:employee_no/direct-reports` | `erp.view_employee` | Manager hierarchy |

**Kafka** (`iag.operations`): `erp.employee.*`, `erp.leave.*`, `erp.production_order.*` — see [`docs/FRONTEND_INTEGRATION.md`](docs/FRONTEND_INTEGRATION.md).

Payroll remains in **iag-finance** (consume ERP events; no payroll API here). See [`shared/services/finance/docs/PAYROLL_ERP_BOUNDARY.md`](../../../shared/services/finance/docs/PAYROLL_ERP_BOUNDARY.md).

## Docs

- [`docs/FRONTEND_INTEGRATION.md`](docs/FRONTEND_INTEGRATION.md)
- [`docs/openapi.yaml`](docs/openapi.yaml)

## Quick start

```bash
cd services/operations/erp
cp config/.env.example .env
go run ./cmd/server
curl http://localhost:4001/health
curl -H "Authorization: Bearer $TOKEN" http://localhost:8080/api/v1/erp/api/v1/bootstrap
```

Registry: [`subrepos.json`](../../../subrepos.json)
