# Invisi Session

Managed wallet state, persistence and operation recovery.

Module version: `1.2.0`. See the [SDK repository](https://github.com/invisi-labs/invisi-sdk-go) for the six-module dependency boundary.

# Managed wallet sessions

Import `github.com/invisi-labs/invisi-sdk-go/session` when the SDK should manage inventory, canonical refresh, reservations, private history and durable operations. Stateless callers use `sdk` without this package or a database driver.

```go
invisi := sdk.NewInvisi(sdk.InvisiOptions{
    Provider: provider,
    ProtocolRPC: protocolRPC,
    Prover: localProver,
})
managed, err := session.Connect(ctx, session.Options{
    Invisi: invisi,
    Wallet: wallet, // Public material only.
    Protocol: pool,
    Store: store,
})
```

`Connect` validates the pinned Protocol and RPC deployment before returning. Wallet contains only public material. Connect takes no wallet executor, viewing provider or authorization callback. Shared infrastructure contains no default signing authority. The geth signer and optional public-funding signer remain separate from private wallet authorization.

Use `managed.PreviewTransferFee(ctx, request)` for transfers, batches and withdrawals, or `managed.PreviewShieldFee(ctx, request)` for Shield. Each returns a local gas estimate, a deadline, proof capacity and an unsigned intent for `relay.EstimateQuote(ctx, preview.Intent)`. A pinned compact history uses its TrustedProvider to check the selected notes. Repeated recipients share a lookup within one estimate. The preview creates no reservation or resumable operation. After confirmation, start a fresh `PrepareTransfer` or `PrepareShield` and use the normal authorization and submission flow.

`pending, err := managed.Refresh(ctx, options)` stages a bounded public page without advancing private inventory. `pending.Decrypt(ctx, appDecryptor)` invokes the explicitly supplied `sdk.DeliveryDecryptor` and commits each validated account batch with its coverage. SDK validation binds plaintext to owner, token, deployment, commitment and Credit receiving keys. Concurrent application, stale pending revisions and reuse after success reject. See shared history below for ambiguity, resumption and current-state checks.

Stored Credit records and history expose `GrantStatus`: 0 is unknown, 1 is active, and 2 is permanently disabled. `Revoked` means status 2 only. Unknown records remain visible but cannot be selected or newly reserved for draw/update. Canonical status observations retain their block; replaying older receipts preserves later scoped observations and permanent disables across successor commitments.

Authorization exports `operation.ExportWalletAuthorization(ctx)`, accepts an ordinary geth EIP-712 signature through `WithWalletSignature`, then proves. Public funding and revocation have their own frozen typed-data requests. Refresh unseen deliveries before Credit reconciliation; already authenticated stored openings can be reused.

`session.NewMemoryWalletStore` is explicitly ephemeral. For persistence, import `session/sqlite`, provide an application-owned database, and construct `session.NewEncryptedWalletCodec` with an application-owned encryption key. Back up the database and key separately. Failed local work never advances the store revision.

Managed `Operation` uses the same preparation, statements, signatures, witnesses, proof validation and calldata as `sdk.PreparedTransaction`, and additionally tracks persistent worker leases, reservations, submission and canonical reconciliation. `SendTransaction` delegates to an optional geth signer and does not wait. Both paths can export calldata for external submission.

For a managed operation, geth signs without broadcasting. The session checks the wallet revision, worker lease and original chain checkpoints after signing. It records the transaction hash before dispatch and checks authority again before calling the backend. If this last check fails, the SDK withholds the transaction. The signed transaction may already be available to the external signer, so the wallet keeps the recorded hash and input reservations. Resume and reconcile the original hash in this case or if the backend loses its reply. A plain `sdk.TransactionCall` has no journal association.

All packages belong to the existing Go module and share its version. No compatibility exports remain under `sdk` or `sdk/sqlite`.

## Collecting known Notes

`managed.RefreshState(ctx)` retains its default transaction preparation snapshot.
Hosts that only need current inventory can use
`managed.RefreshStateWithOptions(ctx, session.StateRefreshOptions{InventoryOnly: true})`.
This still checks the deployment, every known Note/Credit nullifier, Credit
revocation, canonical anchors and pending operations, but does not preload
memberships, token code, nonce or allocation for unrelated transactions. It
discards any older preparation snapshot; subsequent preparation reads the
selected inputs online. Live state reads are limited to four workers at one
numeric block and merged only after all reads and canonical/identity checks
succeed. Root acceptance is checked again during every online refresh, including
paths retained at the same block. Submission validation remains required.

`managed.ImportNotes(ctx, []sdk.NoteInput{...})` authenticates locally held openings against the session owner, deployment, commitment, canonical membership and consumption state. It preserves spent flags and reservations, and does not claim that undiscovered history has been scanned.

`managed.PrepareCollection(ctx, token, recipient, commitments, session.CollectionOptions{Deadline: deadline})` reserves exactly those available Notes and prepares their full sum as one withdrawal without change or public funding. The options argument is optional; set an absolute Unix deadline long enough for local proving when using large circuit capacities. The selected inputs and deadline remain frozen across persistence and recovery.

Quote through the existing Broadcaster client with `FeeSource: sdk.BroadcasterFeePayout` and a positive `MaxFeeAmount`. This source is restricted to pure unfunded withdrawals: each quote deducts its fee from the original gross Note sum, requires a positive net payout and owner authorization, and creates no change or extra inputs. Sign the final quoted statement before proving and submitting through the ordinary operation workflow.

When `rpc.NewTrustedProvider` supplies chain reads over Protocol RPC, the operator explicitly trusts that service for chain state. Deployment pinning and consistency checks do not provide independent chain authentication. The RPC service sees membership and consumption queries; keep openings, signing keys and proof witnesses local.

## Shared public history

Share one `PublicHistory` across accounts for a deployment. Sessions using the same `sdk.Invisi` and Protocol handle share an in-memory instance by default. Public cache entries contain no account keys or openings.

- `rpc.TrustedProvider` selects `session.CompactHistory` by default. It uses `invisi_getEvents` and trusts the Protocol RPC service for chain facts.
- Other providers select `session.ReceiptHistory` by default. This path uses the Note and Credit update methods, authenticates each candidate receipt and verifies public insertion positions.
- Set `PublicHistoryOptions.Mode` explicitly to choose either path. Compact discovery with an independent provider still trusts the index for transaction contents and completeness. The provider verifies coverage endpoints, owned source blocks, membership roots and current state. Receipt audit requires an independent provider to authenticate receipts independently.

Compact and receipt caches use separate keys. Returning a compact-scanned account to receipt mode requires a reset scan. Errors never trigger an automatic switch of modes.

```go
publicStore, err := sqlite.NewPublicHistoryStore(ctx, database, session.PublicRetention{})
if err != nil { return err }
history, err := session.NewPublicHistory(session.PublicHistoryOptions{
    Store: publicStore, Protocol: protocol, Provider: provider,
    Mode: session.CompactHistory,
    ProtocolRPC: protocolRPC.WithProvider(provider),
})
if err != nil { return err }
privateStore, err := sqlite.NewWalletStore(ctx, database, accountCodec)
if err != nil { return err }
a, err := session.Connect(ctx, session.Options{
    Invisi: invisi, Wallet: walletA, Protocol: protocol,
    Store: privateStore, PublicHistory: history,
})
if err != nil { return err }
pending, err := a.Refresh(ctx, session.RefreshOptions{})
if err != nil { return err }
_, err = pending.Decrypt(ctx, appDecryptorA)
```

SQLite uses separate `invisi_public_history` metadata and `invisi_public_history_pages` payload tables in the same host-owned database as encrypted account records. Public rows need no account encryption key. A second account can use another private Store/codec and the same history. `ScanHistory(ctx, decryptor, ScanOptions{Offline:true})` reuses retained data without network calls. Receipt mode reuses prior position checks. Compact mode returns `ErrOnlineMembershipRequired` before accepting a newly owned output offline. Newly recovered offline assets have no fresh consumption observation, so `GetFundsStatus` excludes them until an online state refresh.

| Method | Responsibility |
| --- | --- |
| `SynchronizeHistory(ctx, options)` | Fetch, validate and persist public pages, including empty ranges; no decryption. An explicit FromBlock pointer requests a forward range. |
| `ScanHistory(ctx, decryptor, options)` | Scan account gaps and atomically commit each page's inventory, unresolved candidates and private coverage. Online mode downloads missing payloads as needed. |
| `Refresh(ctx, options)` / `pending.Decrypt(ctx, decryptor)` | Stage the first complete local batch, then process the rest through the same scan pipeline. |
| `RefreshState(ctx)` | Check known nullifiers, Credit revocation and externalized in-flight operations at the current primary-chain head. |
| `RetryUnresolved(ctx, decryptor, options...)` | Retry ambiguous deliveries without advancing discovery coverage; default online verifies canonical anchors and consumption, while `RetryUnresolvedOptions{Offline: true}` leaves recovered funds unchecked. Recovered inputs inherit pending Note and Credit reservations in the same commit. A recovered Credit parent schedules its chronological successor pass. |
| `GetScanStatus(ctx)` | Read checkpoint metadata: public/private coverage, gaps, recovery boundary, suggested work and exact block progress. |
| `GetFundsStatus(ctx, token)` | Report known fresh unspent, unreserved funds, independently of missing historical ranges. Preparation revalidates eligibility. |

The local page size defaults to 100 and has a maximum of 256. Compact mode counts changed heights per local batch. Each network range spans up to 1,000,000 heights, including gaps. Empty intervals advance by validated coverage without reading every header. Fragmented heights wait for their final part. Only validated coverage advances account history. Heights above a verified compact tip stay eligible for future scans. Direct `PublicHistory.Page` calls require complete coverage and return `ErrCompactHistoryPending` on a shortened result.

Compact discovery reuses the transaction decoder and local account detector. Only authenticated owned outputs and recovered Credit successors require membership paths. A retained root can be newer than the delivery. The wallet checks the delivery at its source, chooses a root within both the indexed and local chain heights, and verifies that root at the current chain observation. Only the completed page advances discovery. Compact transactions expose decoded batches with nil receipt and header fields. State refresh and preparation still check consumption and authorization.

Compact account scans start with the newest missing height and work backwards. Subsequent calls first extend the newest covered window forwards, then recover older gaps. The scan request stops at the lowest of the indexed height, live chain height and optional `ToBlock`. A range entirely above the index adds no coverage. An unavailable tip does not block recovery of older gaps.

`Reset: true` replaces account inventory when the first verified batch commits. Compact resets check the previous account branch, include archived payment journals and remove orphaned inventory in that first write. Rediscovered Notes and Credits inherit outstanding input reservations. If an offline reset lacks a matching endpoint for the previous branch, the wallet retains the checkpoint and blocks submission until an online scan can verify it. A pending compact reset with no complete batch returns `ErrCompactHistoryPending` and leaves existing inventory intact.

Progress callbacks distinguish processing and committed phases for forward discovery, backward recovery and Credit replay. Each call freezes its requested upper bound. A cancellation or failed batch preserves earlier commits. Start a fresh `Refresh` or `ScanHistory` to resume outstanding ranges.

### Completion and follow-up scans

In compact mode, `GetScanStatus` reports the chain reader's `ChainHeight`, the authenticated discovery target `IndexedHeight` and an optional, independently verified `FinalizedHeight`. Each observation is bounded by both the reader height and the Protocol RPC indexed head. The account keeps the highest verified target and its hash across cache replacement. A shorter manual `ToBlock`, a temporarily lagging index or a truncated response cannot lower that target. A verified fork can replace it. A successful poll with a future `FromBlock` persists the observed target even if there are no pages to request. Only validated `Covered` intervals advance discovery. Without an independently observed index height, the status reports `discover-head` and omits the target and progress ratios. Finality requires a canonical native finalized checkpoint bounded by that target. Old cached page ends cannot establish finality.

Recent, recovery and overall progress, missing ranges and suggested work use the indexed target. With chain height 110, index height 108 and finality at 105, discovery must cover 106 through 108 too. A hole at 80 still needs backward recovery even after reaching 108. `IsSynced` requires continuous account coverage through the target and completion of chronological Credit replay. Receipt mode continues to use the primary chain head.

For background balance updates use `ScanHistory(ctx, decryptor, ScanOptions{InventoryOnly: true})` in online compact mode. This skips offline signing preloading. The default scan still prepares offline material. Receipt mode, offline scans and `SkipStateRefresh` retain their existing behavior.

An initial full inventory read establishes a private baseline. Contiguous pages reuse unchanged observations for at most 300 seconds of chain time. New outputs and matching spends require independent reads. A gap to the live observation, reset, branch change, outstanding reservation or unresolved payment requires a full read. Conflicting spend results abort the page. History recovery can combine gaps within the RPC span, but only verified pages advance coverage. A scan never authorizes a payment. Use the normal live preparation and reconciliation paths before sending.

Keep calling `ScanHistory` or `Refresh` periodically even when `NextAction` is `none`. A quiet chain can finalize older blocks without adding events. `GetScanStatus` reads local metadata only. An offline compact scan defaults to the highest retained coverage endpoint and requires the corresponding page payloads. Spend checks use current observations. A synced wallet can still have spent, unverified or reserved inputs.

Public coverage survives eviction. Defaults retain 128 MiB of page payloads, at most 4,096 pages, with an 8 MiB per-page bound. The lowest block pages are evicted first. `history.PruneBefore(ctx, height)` removes whole old payload pages while keeping validated coverage. Online scans refetch evicted history one page at a time; offline scans fail explicitly for missing or corrupt data. An oversized compact batch is processed without retaining its payload. Oversized receipt-backed pages require a smaller page size. These limits bound cache payloads, not all live wallet assets or total process RSS. SQLite file maintenance belongs to the host.

Tasks sharing a PublicHistoryStore instance serialize public downloads and reuse overlapping retained ranges. Compact requests honor cancellation between pages and during transport. Receipt downloads can continue for other subscribers after a waiting caller cancels. Independently opened processes use transactional revision checks, but do not coalesce network requests. The cache trusts host storage integrity; payload digests detect corruption and are not a proof against a malicious host rewriting metadata. Discovery in both modes depends on the index for completeness.

### Recovering a changed branch

Before adopting newer finality, compact scans check each public and account checkpoint against its canonical header. Timeouts, unavailable headers and a lagging index preserve previously committed progress. A conflicting finalized hash stops the scan for investigation. A receipt audit preserves the wallet’s verified finalized checkpoint. If adjacent headers disagree about their parent, the observation cannot advance finality.

An offline append may merge old and new coverage without proving that both belong to the same branch. The wallet retains the unverified endpoints and blocks spending until an online scan checks them. The built-in stores keep a deduplicated index of reversible Note and Credit results, including those above current coverage. The first online compact scan of an older store builds the index from archived journals. Verified account finality prunes the index while preserving the journals.

A confirmed fork above the prior finalized checkpoint advances the public generation. The next online account scan retains each covered interval through that prior checkpoint, keeps older gaps open and rescans the affected suffix. It removes orphaned Notes, Credit grants and unresolved deliveries, rechecks consumption and grant status, and restores reservations before committing. If no verified checkpoint exists, recovery starts at deployment. Older Credit records without a trustworthy origin can also require a full rescan.

Externalized operations, including archived records and submissions with a lost acknowledgement, retain their original transaction or broadcaster identity. Affected workers lose their leases. Those journals permit reconciliation only, including after a restart. Recovery never submits a payment. If two outstanding payments claim an input, resolving one leaves the other reservation in place. A purely local draft that conflicts with a restored payment is marked failed. An unchanged branch still permits an exact retry after an acknowledgement was lost. Receipt mode still requires `ScanHistory(ctx, decryptor, ScanOptions{Reset:true})` after a branch change.

Native detection is optional through `wallet.BatchDeliveryDetector` implemented alongside `DeliveryDecryptor`. Each batch item carries owner, chain, protocol, token, commitment, role, clue and ciphertext; native responses echo the account and return `candidate`, `not-recipient` or `unresolved` for every ID. Private detection keys remain native. Decryption receives clue and owner context too. Return nil plaintext with nil error only for an explicit nonrecipient. Return `wallet.ErrAuthenticationFailed` for ambiguous authentication: the encrypted account store retains it for retry, scanning continues, and asset completeness remains unknown. Locked, cancelled, expired, wrong-account and invalid authenticated plaintext failures abort the batch. Generic errors must never be translated to nonrecipient decisions.

A fresh compact scan starts at the newest missing height and works backward. With existing coverage, it first scans any new tail forward, then fills the remaining gaps from newest to oldest. Suggestions describe entire gaps. Until the first page commits, recent progress uses the first planned RPC window of up to 1,000,000 heights. The first committed page sets the actual boundary. Earlier gaps remain in historical recovery. A verified rollback discards the boundary when no stable checkpoint survives, or clips it to the start of the affected suffix.

`maxScannedHeight` can exceed `fullyScannedHeight`: coverage 100–300 and 900–1,000 has max 1,000, contiguous prefix 300 and gap 301–899. Status progress counts blocks; an empty denominator has a nil ratio and is complete. `ScanComplete` requires contiguous canonical coverage through the mode-specific target. Compact Credit recovery tracks the highest actual account coverage, extending an active replay as newer batches commit. Unresolved ambiguity is reported separately. Credit parents stay active while a persisted target/revision/cursor controls chronological successor replay; an older snapshot cannot clear a newer replay obligation.

## Bounded private history

SQLite migrates existing encrypted single-blob accounts on the next successful write. Changed records are individually encrypted with scope/locator associated data; encrypted metadata binds active row digests, counts, account revision, scan coverage and Credit replay metadata. Failed transactions preserve the old blob/rows. Missing, replayed or tampered active rows fail instead of silently appearing as an empty wallet. Account-scoped encrypted routing uses an independent random index secret, not public commitments. Database routing still reveals categories, row counts and discovery order.

Memory and SQLite stores retain 128 terminal records per collection by default. Set `MemoryWalletStoreOptions{RecentRecords:n}` or SQLite `WalletStoreOptions{RecentRecords:n}` explicitly, including zero. Older terminal Notes, Credits and operations move to cold archives. Live inventory, unresolved deliveries, reservations, pending journals and uncertain externalized authority stay active; these categories may grow and are never silently discarded. The store keeps consumed Credit parents available until continuous discovery reaches the consumption check and any pending successor replay finishes. Both owner and spender can then recover from the authenticated transition even when the child delivery cannot be decrypted.

Use `GetHistoryPage(ctx, HistoryPageOptions{Direction:"incoming", Limit:50})` or `Direction:"outgoing"` for normal screens. Entries expose the existing business history view, plus `Archived` and `Canonical`. A token filter applies to the selected underlying page: an empty filtered result can still have a continuation cursor. Cursors bind account, kind and wallet revision; restart paging when state changes. Raw adapter users can `ReadRecords` for `notes`, `credits`, `operations`, `credit-operations` or `unresolved`. SQLite pages archives directly without loading the entire archive. `GetHistory` remains an explicitly unbounded compatibility view and rejects mixed revisions. Custom WalletStore adapters retain their existing contract; paging fails explicitly unless they implement `RecordWalletStore`.

Archived records are not chain finality. Records from a previous public generation report canonical state `unknown`. The host owns account export, backup, deliberate deletion and database lifecycle.

Preparation keeps the existing API: independent input checks and output work use at most four workers per group, with statement order preserved. The frame reads metadata instead of loading the full inventory twice. Block-bound public reads are operation-local, retained for at most 30 seconds and 1,024 entries; chain identity, canonical headers and latest funding nonces remain live. Broadcaster quotation reprices the frozen plan rather than rebuilding business outputs.

SQLite keeps an instance-local authenticated decode cache (512 records, 8 MiB weighted by ciphertext/plaintext size). Every read still checks the current encrypted row and authenticated manifest; returned values are detached, changed bytes are authenticated again, and cached plaintext is never persisted.

### Synchronized preparation and offline export

A successful online `Refresh`/`ScanHistory` state refresh retains preparation evidence in the existing encrypted wallet metadata. It includes the real canonical header, deployment binding, owned Note/Credit paths, consumption observations, per-owner/token/grant-ID status observations and funding nonce. Paths and root checks already authenticated by normal sync are reused; incremental refresh checks root acceptance before reusing older paths. Public history keeps only a bounded transient copy of authenticated public paths, without private openings or a new persistent public schema.

Keep using `PrepareTransfer`, `PrepareShield` and `Credit().Prepare` as before. Cached facts are selected automatically; a missing fact retries the existing online path. Reopening a session with the same encrypted store and pinned Protocol supports offline preparation, EOA authorization, local proving and calldata export. Offline creation needs a preselected grant ID and its exact captured status-0 observation; a snapshot cannot establish absence for fresh random IDs. Unknown tokens/payers and contract-wallet authorization may still require online data or verification. Canonical anchor timestamps stay historical; cached construction uses the later of local time and the anchor for candidate deadlines and usage periods. Fresh canonical chain time remains mandatory before a new Credit payment submission.

A cached operation exposes `SubmissionValidation: "required"`. Exported calldata is not permission to submit: call `operation.ValidateSubmission(ctx)` immediately before a host sends it. Credit operations expose the same method. Session-managed sending and first Broadcaster submission perform the live check automatically. These checks validate deployment and canonical state, accepted roots, consumed inputs, deadlines, funding nonce/signature, scoped Credit status and any payer balance/Protocol allowance. They never treat a historical snapshot as current spending authority. A quote still requires the selected Broadcaster's online service.

### Scheduled broadcaster submissions

Pass `sdk.BroadcasterQuoteOptions{MaxFeeAmount: maxFee, Schedule:
&sdk.ScheduleOptions{PublishAfter: "2000000100"}}` to `client.Quote(ctx, operation, options)` before
signing or proving. `ExecuteBefore` is optional and defaults to the server's
advertised execution window (normally 300 seconds). Capabilities are bound to
the selected endpoint, chain and protocol. Prepare the operation, funding
authorization and permit with deadlines covering `executeBefore` plus the
advertised `minDeadlineSlackSeconds`; scheduling never silently extends signed
business deadlines. The server's advertised maximum delay
is honored, so deployments can configure a limit other than seven days.

The SDK generates a random 32-byte cancellation secret and persists it locally
with the signed quote and frozen broadcaster request before the first submit
attempt. Submission IDs are opaque and allocated by the server; the SDK stores
the actual response ID before returning it. With a known ID, `client.Submit(ctx, operation)`
only looks up that ID, even if the service cannot find it. If the acknowledgement was lost
before the wallet learned the ID, an explicit retry on the original branch can recover
the ID by replaying the exact frozen request idempotently. A changed branch requires
reconciliation. Recover the ID before calling `client.Cancel(ctx, operation)`. Cancellation never creates
a remote job for an operation that has not been submitted. Quotes and submission RPCs
carry only its Keccak-256 hash. Use encrypted storage for raw operation snapshots and backups; JSON deliberately
retains the secret for recovery, while normal Go formatting redacts it.
`client.Cancel(ctx, operation)` sends the secret to the same endpoint;
inputs remain reserved on errors or any response other than `cancelled`; an unacknowledged cancellation returns an error. An
explicit cancellation acknowledgement is persisted before canonical state refresh;
if refresh fails, a resumed operation can retry reconciliation while the
broadcaster is offline. Canonical state refresh must finish before reservations
are released. Reconcile submitted transactions normally if cancellation loses
the race to publication. Provenance remains the ordinary admission policy;
scheduling fields are never sent to Provenance.

Low-level callers can use `broadcaster.NewCancelToken()`,
`EstimateQuote(ctx, data, schedule)`, `GetQuote(ctx, data, trust, schedule)` and
`CancelTransaction(ctx, id, token)`. Store the secret before sending the transaction, and
retain it when a transport error leaves admission uncertain.

Credit scheduling supports create, update, draw and revoke. Low-level `credit/session.Options.CheckCancellation` must check anchored canonical consumption and scoped grant status independently of expired authorization or payer allowance; `WalletSession.Credit()` supplies that checker. An acknowledged cancellation retains reservations until this check succeeds.

## Contributing

See the [contribution guidelines](../README.md#contributing) for issues, pull requests, validation, and handling sensitive material.

## Display balances and recover outgoing history

Use `Balance(ctx, token).DisplayKnown` from the returned snapshot for display. It includes checked, unreserved notes and `PendingChange` and can be partial during discovery. An expected return is removed when the corresponding checked output takes its place or when the operation fails. A legacy archive without delivery evidence can omit pending change. Only `AvailableKnown` and the usual preparation checks apply to payments. An unresolved submission must be reconciled before any retry.

`GetHistory` includes `RecoveredSpends` alongside the local `Outgoing` journal. A matching local payment takes precedence and returned outputs are excluded from incoming payments. `GetHistoryPage` pages stored records. Its outgoing cursor covers journals only. For a separate scan-derived view, `GetRecoveredSpends` returns all matched transaction and token pairs, including those covered by local journals. Do not add both projections together.

Scan-derived funding uses the authenticated public deposit payer and owned spent inputs independently of the gas payer. A pure public payment has positive `Amounts.Funding` and zero `Debited`. A mixed payment has both. A shield can create an incoming private note. Owned change in a transfer is excluded from incoming history.

All amounts are in base units. When ownership and public flows are complete, `Amounts.Payment` equals the inputs plus public funding less wallet returns and the protocol fee. The payment includes public withdrawals. Omit unavailable details when `Amounts` is nil. Private recipients cannot be inferred from a net amount. `GetSpendNetworkFee(ctx, row.TransactionHash, row.Block)` optionally checks the signed transaction and canonical receipt for the actual gas payer and native gas cost. Count that cost once per transaction, including for aggregates.

When `RepairFrom` is present on an upgraded compact wallet, call `RecoverSpendHistory(ctx, cursor)` starting with that height. Continue with the returned height until nil, checking errors before advancing the cursor. Each call processes at most one page. It leaves discovery coverage and the payment journal intact. A revision conflict requires a fresh snapshot. Recovery never signs or submits a payment.
